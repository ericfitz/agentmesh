package sessionstate

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/procs"
)

func sampleDelivery() Delivery {
	return Delivery{
		HumanSeen: []Seen{{Kind: "api", Seq: 5, TS: 9}, {Kind: "slack", Channel: 3, SlackTS: "1700.0001"}},
		Known:     []int64{1, 2, 3},
		Pending:   &Batch{Token: "b1", Human: []Seen{{Kind: "api", Seq: 7, TS: 11}}},
	}
}

func setDelivery(t *testing.T, dir, session string, d Delivery) {
	t.Helper()
	if _, err := UpdateDelivery(dir, session, func(_ File, got *Delivery) error { *got = d; return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateDelivery(t *testing.T) {
	dir := t.TempDir()
	base := sample("s1")
	base.Parked = true
	if err := Write(dir, base); err != nil {
		t.Fatal(err)
	}
	want := sampleDelivery()
	out, err := UpdateDelivery(dir, "s1", func(f File, d *Delivery) error {
		if f.Session != "s1" || len(d.HumanSeen) != 0 {
			t.Errorf("fn got %+v", f)
		}
		*d = want
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Read(dir, "s1")
	if err != nil || !reflect.DeepEqual(got, out) || !reflect.DeepEqual(got.Delivery, want) {
		t.Fatalf("Read = %+v, %v; UpdateDelivery returned %+v", got, err, out)
	}
	got.Delivery = Delivery{}
	if !reflect.DeepEqual(got, base) || !got.Parked {
		t.Fatalf("other fields changed: %+v want %+v", got, base)
	}
	// A second identical update writes the same file.
	p := filepath.Join(Dir(dir), "s1.json")
	b1, _ := os.ReadFile(p)
	setDelivery(t, dir, "s1", want)
	b2, _ := os.ReadFile(p)
	if !bytes.Equal(b1, b2) {
		t.Fatal("a second identical update changed the file")
	}
}

func TestUpdateDeliveryNoFile(t *testing.T) {
	dir := t.TempDir()
	_, err := UpdateDelivery(dir, "missing", func(File, *Delivery) error { t.Error("fn ran"); return nil })
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(Dir(dir)); err == nil {
		t.Fatal("UpdateDelivery created the directory")
	}
	if _, err := UpdateDelivery(dir, "../x", func(File, *Delivery) error { return nil }); err == nil {
		t.Fatal("a bad session id was accepted")
	}
}

func TestUpdateDeliveryAbort(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, sample("s1")); err != nil {
		t.Fatal(err)
	}
	setDelivery(t, dir, "s1", sampleDelivery())
	p := filepath.Join(Dir(dir), "s1.json")
	before, _ := os.ReadFile(p)
	boom := errors.New("boom")
	_, err := UpdateDelivery(dir, "s1", func(_ File, d *Delivery) error { d.Known = nil; return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	after, _ := os.ReadFile(p)
	if !bytes.Equal(before, after) {
		t.Fatal("an aborted update changed the file")
	}
}

func TestUpdateDeliveryTrimsKnown(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, sample("s1")); err != nil {
		t.Fatal(err)
	}
	out, err := UpdateDelivery(dir, "s1", func(_ File, d *Delivery) error {
		for i := int64(0); i < MaxKnown+10; i++ {
			d.Known = append(d.Known, i)
		}
		return nil
	})
	if err != nil || len(out.Known) != MaxKnown || out.Known[0] != 10 {
		t.Fatalf("known = %d entries (first %v), %v", len(out.Known), out.Known[:1], err)
	}
}

func TestWriteKeepsDelivery(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, sample("s1")); err != nil {
		t.Fatal(err)
	}
	want := sampleDelivery()
	setDelivery(t, dir, "s1", want)
	for name, f := range map[string]File{
		"empty": sample("s1"),
		"stale": func() File {
			f := sample("s1")
			f.Delivery = Delivery{HumanSeen: []Seen{{Kind: "api", Seq: 99}}, Known: []int64{99}, Pending: &Batch{Token: "old"}}
			return f
		}(),
	} {
		f.DisplayName = "changed " + name
		if err := Write(dir, f); err != nil {
			t.Fatal(err)
		}
		got, err := Read(dir, "s1")
		if err != nil || !reflect.DeepEqual(got.Delivery, want) || got.DisplayName != f.DisplayName {
			t.Fatalf("%s: %+v, %v", name, got, err)
		}
	}
}

func TestWriteNewSessionHasNoDelivery(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, sample("s1")); err != nil {
		t.Fatal(err)
	}
	setDelivery(t, dir, "s1", sampleDelivery())
	src, _ := Read(dir, "s1")
	src.Session = "s2"
	if err := Write(dir, src); err != nil {
		t.Fatal(err)
	}
	got, err := Read(dir, "s2")
	if err != nil || !reflect.DeepEqual(got.Delivery, Delivery{}) {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestSetParkedKeepsDelivery(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, sample("s1")); err != nil {
		t.Fatal(err)
	}
	want := sampleDelivery()
	setDelivery(t, dir, "s1", want)
	for _, parked := range []bool{true, false} {
		if err := SetParked(dir, "s1", parked); err != nil {
			t.Fatal(err)
		}
		got, err := Read(dir, "s1")
		if err != nil || got.Parked != parked || !reflect.DeepEqual(got.Delivery, want) {
			t.Fatalf("parked=%v: %+v, %v", parked, got, err)
		}
	}
}

func TestTwoWriters(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, sample("s1")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := UpdateDelivery(dir, "s1", func(_ File, d *Delivery) error {
				d.Known = append(d.Known, int64(i))
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			f := sample("s1")
			f.DisplayName = "w"
			if err := Write(dir, f); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got, err := Read(dir, "s1")
	if err != nil || len(got.Known) != 8 {
		t.Fatalf("known = %v, %v", got.Known, err)
	}
	seen := map[int64]bool{}
	for _, k := range got.Known {
		seen[k] = true
	}
	if len(seen) != 8 {
		t.Fatalf("entries lost: %v", got.Known)
	}
}

func TestSeenKinds(t *testing.T) {
	a := Seen{Kind: "api", Seq: 5, TS: 9}
	s := Seen{Kind: "slack", Channel: 5, SlackTS: "9"}
	if a == s {
		t.Fatal("an api entry equals a slack entry")
	}
	if a != (Seen{Kind: "api", Seq: 5, TS: 9}) {
		t.Fatal("equal entries differ")
	}
}

func TestHeaderDocMatchesFile(t *testing.T) {
	fields := func(typ reflect.Type) map[string]string {
		m := map[string]string{}
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if f.Anonymous {
				continue
			}
			m[f.Name] = string(f.Tag)
		}
		return m
	}
	hf := fields(reflect.TypeFor[headerDoc]())
	for _, n := range []string{"HumanSeen", "Known", "Pending"} {
		df, _ := reflect.TypeFor[Delivery]().FieldByName(n)
		if hf[n] != string(df.Tag) {
			t.Errorf("%s tag %q, Delivery has %q", n, hf[n], df.Tag)
		}
		delete(hf, n)
	}
	ff := fields(reflect.TypeFor[File]())
	if !reflect.DeepEqual(hf, ff) {
		t.Fatalf("headerDoc members %v differ from File's %v", hf, ff)
	}
	// ReadHeader fills every one of them.
	dir := t.TempDir()
	f := sample("s1")
	f.Parked, f.HarnessClientVersion, f.LogFile = true, "9", "/x/mcp-1.log"
	if err := Write(dir, f); err != nil {
		t.Fatal(err)
	}
	setDelivery(t, dir, "s1", sampleDelivery())
	h, err := ReadHeader(dir, "s1")
	if err != nil || !reflect.DeepEqual(h, f) {
		t.Fatalf("ReadHeader = %+v, %v; want %+v", h, err, f)
	}
}

func TestLargeStateFile(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, sample("s1")); err != nil {
		t.Fatal(err)
	}
	big := Delivery{}
	for i := 0; i < 50000; i++ {
		big.HumanSeen = append(big.HumanSeen, Seen{Kind: "api", Seq: int64(i), TS: int64(1700000000000 + i)})
	}
	for i := 0; i < MaxKnown; i++ {
		big.Known = append(big.Known, int64(i))
	}
	setDelivery(t, dir, "s1", big)
	within := func(name string, fn func()) {
		t.Helper()
		start := time.Now()
		fn()
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s took %v", name, d)
		}
	}
	within("Read", func() {
		f, err := Read(dir, "s1")
		if err != nil || len(f.HumanSeen) != 50000 || len(f.Known) != MaxKnown {
			t.Fatalf("Read: %d, %d, %v", len(f.HumanSeen), len(f.Known), err)
		}
	})
	within("UpdateDelivery", func() {
		_, err := UpdateDelivery(dir, "s1", func(_ File, d *Delivery) error {
			d.HumanSeen = append(d.HumanSeen, Seen{Kind: "api", Seq: 50000})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	within("ReadHeader", func() {
		if _, err := ReadHeader(dir, "s1"); err != nil {
			t.Fatal(err)
		}
	})

	// ReadHeader does not decode the members: a malformed one still reads.
	p := filepath.Join(Dir(dir), "s2.json")
	b, _ := os.ReadFile(filepath.Join(Dir(dir), "s1.json"))
	i := strings.Index(string(b), `"human_seen"`)
	j := strings.Index(string(b), `"known"`)
	if i < 0 || j < i {
		t.Fatal("unexpected layout")
	}
	bad := strings.Replace(string(b[:i])+`"human_seen": "not a list",`+"\n  "+string(b[j:]), `"session": "s1"`, `"session": "s2"`, 1)
	if err := os.WriteFile(p, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := ReadHeader(dir, "s2")
	if err != nil || h.Identity != "alice" {
		t.Fatalf("ReadHeader of a malformed member: %+v, %v", h, err)
	}
	if _, err := Read(dir, "s2"); err == nil {
		t.Fatal("Read accepted a malformed human_seen")
	}
}

func TestListReadsHeaders(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, sample("s1")); err != nil {
		t.Fatal(err)
	}
	setDelivery(t, dir, "s1", sampleDelivery())
	p := filepath.Join(Dir(dir), "s1.json")
	b, _ := os.ReadFile(p)
	s := strings.Replace(string(b), `"human_seen": [`, `"human_seen": "not a list", "x_old": [`, 1)
	i := strings.Index(s, `"x_old"`)
	j := strings.Index(s, `"known"`)
	s = s[:i] + s[j:]
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir, "s1"); err == nil {
		t.Fatal("Read accepted the malformed member")
	}
	all, err := List(dir)
	if err != nil || len(all) != 1 || !reflect.DeepEqual(all[0].Delivery, Delivery{}) || all[0].Identity != "alice" {
		t.Fatalf("List = %+v, %v", all, err)
	}
	h, ok, err := ForHarness(dir, procs.Ref{Pid: 10, Start: 5})
	if err != nil || !ok || h.Session != "s1" {
		t.Fatalf("ForHarness = %+v, %v, %v", h, ok, err)
	}
}
