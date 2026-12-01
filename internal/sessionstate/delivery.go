package sessionstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"reflect"

	"github.com/ericfitz/agentmesh/internal/atomicfile"
	"github.com/ericfitz/agentmesh/internal/strictjson"
)

// Delivery is what the client layer keeps for a session (spec 2 section 4.13).
// Only UpdateDelivery changes it; Write never writes its caller's copy. The
// members are plain data: this package applies no rule to them.
type Delivery struct {
	HumanSeen []Seen  `json:"human_seen,omitempty"`
	Known     []int64 `json:"known,omitempty"`
	Pending   *Batch  `json:"pending,omitempty"`
}

// Seen is one human message ID, of kind "api" (Seq and TS) or "slack"
// (Channel and SlackTS). Two Seen values are equal only when every member is.
type Seen struct {
	Kind    string `json:"k"`
	Seq     int64  `json:"seq,omitempty"`
	TS      int64  `json:"ts,omitempty"`
	Channel int64  `json:"ch,omitempty"`
	SlackTS string `json:"slack_ts,omitempty"`
}

// Batch is the pending batch of a receive that was not acknowledged yet.
type Batch struct {
	Token string `json:"token"`
	Human []Seen `json:"human,omitempty"`
}

// MaxKnown bounds Delivery.Known: UpdateDelivery keeps the newest MaxKnown
// entries.
const MaxKnown = 4096

// UpdateDelivery re-reads the session's file under sessions/.state.lock, runs
// fn on its Delivery and replaces the file atomically. fn's error aborts with
// nothing written. A session with no file is fs.ErrNotExist. It returns the
// file as written.
func UpdateDelivery(dataDir, session string, fn func(f File, d *Delivery) error) (File, error) {
	if err := checkSession(session); err != nil {
		return File{}, err
	}
	if _, err := os.Stat(path(dataDir, session)); errors.Is(err, fs.ErrNotExist) {
		return File{}, err // no lock directory or file is created
	}
	unlock, err := lockState(dataDir)
	if err != nil {
		return File{}, err
	}
	defer unlock()
	f, err := Read(dataDir, session)
	if err != nil {
		return File{}, err
	}
	d := f.Delivery
	if err := fn(f, &d); err != nil {
		return File{}, err
	}
	if n := len(d.Known); n > MaxKnown {
		d.Known = d.Known[n-MaxKnown:]
	}
	f.Delivery = d
	if err := writeLocked(dataDir, f); err != nil {
		return File{}, err
	}
	return f, nil
}

// headerDoc is File with the delivery members as raw JSON, so ReadHeader
// never builds them. TestHeaderDocMatchesFile keeps its members equal to
// File's.
type headerDoc struct {
	Session              string `json:"session"`
	Identity             string `json:"identity"`
	Profile              string `json:"profile"`
	DisplayName          string `json:"display_name"`
	ResumeToken          string `json:"resume_token"`
	HarnessPID           int    `json:"harness_pid"`
	HarnessStart         int64  `json:"harness_start"`
	HarnessClient        string `json:"harness_client"`
	HarnessClientVersion string `json:"harness_client_version,omitempty"`
	MCPPID               int    `json:"mcp_pid"`
	Primary              bool   `json:"primary"`
	Parked               bool   `json:"parked,omitempty"`
	OpenedAt             int64  `json:"opened_at"`
	LogFile              string `json:"log_file,omitempty"`

	HumanSeen json.RawMessage `json:"human_seen,omitempty"`
	Known     json.RawMessage `json:"known,omitempty"`
	Pending   json.RawMessage `json:"pending,omitempty"`
}

func (h headerDoc) file() File {
	return File{
		Session: h.Session, Identity: h.Identity, Profile: h.Profile,
		DisplayName: h.DisplayName, ResumeToken: h.ResumeToken,
		HarnessPID: h.HarnessPID, HarnessStart: h.HarnessStart,
		HarnessClient: h.HarnessClient, HarnessClientVersion: h.HarnessClientVersion,
		MCPPID: h.MCPPID, Primary: h.Primary, Parked: h.Parked, OpenedAt: h.OpenedAt, LogFile: h.LogFile,
	}
}

func decodeHeader(b []byte) (File, error) {
	var h headerDoc
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&h); err != nil {
		return File{}, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return File{}, errors.New("trailing data after the JSON document")
	}
	if err := strictjson.Check(b, reflect.TypeFor[headerDoc]()); err != nil {
		return File{}, err
	}
	if err := checkSession(h.Session); err != nil {
		return File{}, err
	}
	return h.file(), nil
}

// ReadHeader is Read without the delivery members: they are skipped as raw
// JSON and the returned File's Delivery is empty. The hooks, wait, watch,
// park and List read through it, so a large delivery set costs them a scan,
// not a decode.
func ReadHeader(dataDir, session string) (File, error) {
	if err := checkSession(session); err != nil {
		return File{}, err
	}
	p := path(dataDir, session)
	b, err := atomicfile.Read(p)
	if err != nil {
		return File{}, err
	}
	f, err := decodeHeader(b)
	if err != nil {
		return File{}, fmt.Errorf("sessionstate: %s: %w", p, err)
	}
	if f.Session != session {
		return File{}, fmt.Errorf("sessionstate: %s: session %q does not match the file name", p, f.Session)
	}
	return f, nil
}

// onDiskDelivery returns the delivery members of the session's current file:
// empty when there is no file or it does not parse (Write replaces such a file
// whole, as it always did). Any other read error is returned, so Write never
// drops the members of a file it merely failed to read.
func onDiskDelivery(dataDir, session string) (Delivery, error) {
	b, err := atomicfile.Read(path(dataDir, session))
	if errors.Is(err, fs.ErrNotExist) {
		return Delivery{}, nil
	}
	if err != nil {
		return Delivery{}, err
	}
	var d Delivery
	if json.Unmarshal(b, &d) != nil {
		return Delivery{}, nil
	}
	return d, nil
}
