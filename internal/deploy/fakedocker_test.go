package deploy

import (
	"archive/tar"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/atomicfile"
	"github.com/ericfitz/agentmesh/internal/filelock"
	"github.com/ericfitz/agentmesh/internal/pki"
)

// fakeDirEnv, when set, makes the test binary act as the docker CLI.
const fakeDirEnv = "AGENTMESH_FAKE_DOCKER_DIR"

func TestMain(m *testing.M) {
	if os.Getenv(fakeDirEnv) != "" {
		os.Exit(fakeDocker(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// ---- the test side ----

type fake struct {
	t    testing.TB
	dir  string
	proj string // the project a view holds; "" is the only project the fake knows
}

// project is a view of the fake that reads one compose project's state.
func (f *fake) project(name string) *fake {
	g := *f
	g.proj = name
	return &g
}

// newFake makes a fake docker with its own directory.
func newFake(t testing.TB) *fake {
	t.Helper()
	return &fake{t: t, dir: t.TempDir()}
}

// environ is the environment to pass to Main.
func (f *fake) environ() []string {
	exe, err := os.Executable()
	if err != nil {
		f.t.Fatal(err)
	}
	return []string{"AGENTMESH_DOCKER=" + exe, fakeDirEnv + "=" + f.dir, "AGENTMESH_CONFIG_DIR=" + f.dir}
}

func (f *fake) calls() [][]string {
	b, err := os.ReadFile(filepath.Join(f.dir, "calls.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var calls [][]string
	if err := json.Unmarshal(b, &calls); err != nil {
		f.t.Fatal(err)
	}
	return calls
}

func (f *fake) stdin(i int) []byte {
	b, err := os.ReadFile(filepath.Join(f.dir, fmt.Sprintf("stdin-%d", i)))
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

// set stores a control value: fail (map[string]int), image_id (string),
// admin_exit (int), ps_array (bool).
func (f *fake) set(key string, value any) {
	f.t.Helper()
	path := filepath.Join(f.dir, "control.json")
	ctl := map[string]any{}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &ctl); err != nil {
			f.t.Fatal(err)
		}
	}
	ctl[key] = value
	b, err := json.Marshal(ctl)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// load reads the view's project; a fake view with no project must hold at most
// one.
func (f *fake) load() *fakeState {
	f.t.Helper()
	if f.proj != "" {
		st, err := loadFakeState(f.dir, f.proj)
		if err != nil {
			f.t.Fatal(err)
		}
		return st
	}
	all, err := loadAllFakeStates(f.dir)
	if err != nil {
		f.t.Fatal(err)
	}
	switch len(all) {
	case 0:
		st, _ := loadFakeState(f.dir, "")
		return st
	case 1:
		for _, st := range all {
			return st
		}
	}
	f.t.Fatal("the fake holds several projects: use project(name)")
	return nil
}

// services is service -> state as the fake holds it.
func (f *fake) services() map[string]string {
	out := map[string]string{}
	for name, c := range f.load().Containers {
		out[name] = c.State
	}
	return out
}

func (f *fake) volumes() []string {
	v := append([]string{}, f.load().Volumes...)
	sort.Strings(v)
	return v
}

// tarEntries is what D6 or D7 recorded for a service.
func (f *fake) tarEntries(service string) []fakeEntry { return f.load().Tars[service] }

// ---- the docker side ----

type fakeEntry struct {
	Name   string
	Mode   int64
	SHA256 string
}

type fakeContainer struct {
	State string
	ID    string
	Image string
}

type fakeState struct {
	Containers map[string]*fakeContainer
	Volumes    []string
	Tars       map[string][]fakeEntry
	Key        []byte // PKCS#8 of the fake's ECDSA key, kept with the trust volume
	Installed  string // thumbprint of the installed intermediate
	Humans     []string
	Users      []string // identities of the users list
	NextID     int
	Project    string
}

func statePath(dir, project string) string { return filepath.Join(dir, "state-"+project+".json") }

// loadAllFakeStates reads every project's state, keyed by project.
func loadAllFakeStates(dir string) (map[string]*fakeState, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "state-*.json"))
	if err != nil {
		return nil, err
	}
	out := map[string]*fakeState{}
	for _, p := range paths {
		project := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "state-"), ".json")
		st, err := loadFakeState(dir, project)
		if err != nil {
			return nil, err
		}
		out[project] = st
	}
	return out, nil
}

func loadFakeState(dir, project string) (*fakeState, error) {
	st := &fakeState{Project: project, Containers: map[string]*fakeContainer{}, Tars: map[string][]fakeEntry{}}
	b, err := os.ReadFile(statePath(dir, project))
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, st); err != nil {
		return nil, err
	}
	if st.Containers == nil {
		st.Containers = map[string]*fakeContainer{}
	}
	if st.Tars == nil {
		st.Tars = map[string][]fakeEntry{}
	}
	return st, nil
}

func (st *fakeState) save(dir string) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return os.WriteFile(statePath(dir, st.Project), b, 0o600)
}

func (st *fakeState) newID() string {
	st.NextID++
	return fmt.Sprintf("%s-c%04d", st.Project, st.NextID)
}

func (st *fakeState) addVolume(v string) {
	for _, e := range st.Volumes {
		if e == v {
			return
		}
	}
	st.Volumes = append(st.Volumes, v)
}

// removeVolumes drops every volume; the key lives in the trust volume.
func (st *fakeState) removeVolumes() {
	st.Volumes = nil
	st.Key = nil
	st.Installed = ""
}

type fakeCtl struct {
	Fail      map[string]int `json:"fail"`
	ImageID   string         `json:"image_id"`
	AdminExit int            `json:"admin_exit"`
	PSArray   bool           `json:"ps_array"`
}

func loadFakeCtl(dir string) fakeCtl {
	c := fakeCtl{}
	if b, err := os.ReadFile(filepath.Join(dir, "control.json")); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if c.ImageID == "" {
		c.ImageID = "sha256:1"
	}
	return c
}

// fakeDocker is the fake's main: it answers one docker call and returns its
// exit status. Calls are serialized by a lock in the fake's directory.
func fakeDocker(args []string) int {
	dir := os.Getenv(fakeDirEnv)
	stdin, _ := io.ReadAll(os.Stdin)
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		sayln(os.Stderr, "fake docker:", err)
		return 70
	}
	defer func() { _ = lock.Close() }()
	if err := filelock.Lock(lock); err != nil {
		sayln(os.Stderr, "fake docker:", err)
		return 70
	}
	code, err := fakeCall(dir, args, stdin, os.Stdout, os.Stderr)
	if err != nil {
		sayln(os.Stderr, "fake docker:", err)
		return 70
	}
	return code
}

func fakeCall(dir string, args []string, stdin []byte, stdout, stderr io.Writer) (int, error) {
	// Record the call.
	var calls [][]string
	if b, err := os.ReadFile(filepath.Join(dir, "calls.json")); err == nil {
		if err := json.Unmarshal(b, &calls); err != nil {
			return 0, err
		}
	}
	idx := len(calls)
	calls = append(calls, args)
	b, err := json.Marshal(calls)
	if err != nil {
		return 0, err
	}
	if err := os.WriteFile(filepath.Join(dir, "calls.json"), b, 0o600); err != nil {
		return 0, err
	}
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("stdin-%d", idx)), stdin, 0o600); err != nil {
		return 0, err
	}

	ctl := loadFakeCtl(dir)
	joined := strings.Join(args, " ")
	keys := make([]string, 0, len(ctl.Fail))
	for k := range ctl.Fail {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.Contains(joined, k) {
			sayln(stderr, "fake failure")
			return ctl.Fail[k], nil
		}
	}
	if len(args) == 4 && args[0] == "inspect" && args[1] == "--format" && args[2] == "{{.Image}}" {
		all, err := loadAllFakeStates(dir)
		if err != nil {
			return 0, err
		}
		for _, st := range all {
			for _, c := range st.Containers {
				if c.ID == args[3] {
					sayln(stdout, c.Image)
					return 0, nil
				}
			}
		}
		sayf(stderr, "Error: No such object: %s\n", args[3])
		return 1, nil
	}
	st, err := loadFakeState(dir, projectOf(args))
	if err != nil {
		return 0, err
	}
	code, dirty, err := fakeAnswer(dir, args, stdin, ctl, st, stdout, stderr)
	if err != nil {
		return 0, err
	}
	if dirty {
		if err := st.save(dir); err != nil {
			return 0, err
		}
	}
	return code, nil
}

// projectOf is the compose project a call names, or "".
func projectOf(args []string) string {
	if len(args) >= 3 && args[0] == "compose" && args[1] == "-p" {
		return args[2]
	}
	if len(args) == 5 && args[0] == "volume" {
		return strings.TrimPrefix(args[4], "label=com.docker.compose.project=")
	}
	return ""
}

func eq(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func unexpected(stderr io.Writer, args []string) (int, bool, error) {
	sayf(stderr, "fake docker: unexpected call: %s\n", strings.Join(args, " "))
	return 64, false, nil
}

// fakeAnswer answers one call of the table; dirty says the state changed.
func fakeAnswer(dir string, args []string, stdin []byte, ctl fakeCtl, st *fakeState, stdout, stderr io.Writer) (code int, dirty bool, err error) {
	switch {
	case eq(args, "version", "--format", "{{.Server.Version}}"):
		sayln(stdout, "29.0.0")
		return 0, false, nil
	case eq(args, "compose", "version", "--short"):
		sayln(stdout, "5.0.0")
		return 0, false, nil
	case len(args) == 5 && eq(args[:2], "image", "inspect") && args[2] == "--format" && args[3] == "{{.Id}}":
		sayln(stdout, ctl.ImageID)
		return 0, false, nil
	case len(args) == 5 && eq(args[:4], "volume", "ls", "-q", "--filter") && strings.HasPrefix(args[4], "label=com.docker.compose.project="):
		project := strings.TrimPrefix(args[4], "label=com.docker.compose.project=")
		vols := append([]string{}, st.Volumes...)
		sort.Strings(vols)
		for _, v := range vols {
			if strings.HasPrefix(v, project+"_") {
				sayln(stdout, v)
			}
		}
		return 0, false, nil
	}
	if len(args) < 3 || args[0] != "compose" || args[1] != "-p" {
		return unexpected(stderr, args)
	}
	project := args[2]
	rest := args[3:]
	switch {
	case eq(rest, "ps", "-a", "--format", "json"):
		return fakePS(ctl, st, stdout)
	case eq(rest, "down", "--remove-orphans"):
		st.Containers = map[string]*fakeContainer{}
		return 0, true, nil
	case eq(rest, "down", "-v", "--remove-orphans"):
		st.Containers = map[string]*fakeContainer{}
		st.removeVolumes()
		return 0, true, nil
	}
	if len(rest) < 5 || rest[0] != "-f" || rest[2] != "--project-directory" {
		return unexpected(stderr, args)
	}
	file, stateDir, sub := rest[1], rest[3], rest[4:]
	compose, err := parseCompose(file)
	if err != nil {
		sayf(stderr, "fake docker: %v\n", err)
		return 1, false, nil
	}
	switch {
	case eq(sub, "up", "--no-start", "--remove-orphans"):
		reconcile(st, project, compose)
		for _, svc := range compose.services {
			if st.Containers[svc] == nil {
				st.Containers[svc] = &fakeContainer{State: "created", ID: st.newID(), Image: ctl.ImageID}
			}
		}
		return 0, true, nil
	case eq(sub, "cp", "-", "server:/trust") || eq(sub, "cp", "-", "dex:/etc/dex/deploy"):
		svc, _, _ := strings.Cut(sub[2], ":")
		if st.Containers[svc] == nil {
			sayf(stderr, "Error: no container for service %q\n", svc)
			return 1, false, nil
		}
		var entries []fakeEntry
		tr := tar.NewReader(bytes.NewReader(stdin))
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				sayf(stderr, "Error: bad tar: %v\n", err)
				return 1, false, nil
			}
			data, err := io.ReadAll(tr)
			if err != nil {
				return 1, false, nil
			}
			sum := sha256.Sum256(data)
			entries = append(entries, fakeEntry{Name: h.Name, Mode: h.Mode, SHA256: hex.EncodeToString(sum[:])})
		}
		st.Tars[svc] = entries
		return 0, true, nil
	case eq(sub, "up", "-d", "--wait", "postgres"):
		if !slices.Contains(compose.services, "postgres") {
			sayln(stderr, "no such service: postgres")
			return 1, false, nil
		}
		if st.Containers["postgres"] == nil {
			st.Containers["postgres"] = &fakeContainer{ID: st.newID(), Image: ctl.ImageID}
		}
		st.Containers["postgres"].State = "running"
		return 0, true, nil
	case eq(sub, "run", "--rm", "--no-deps", "-T", "server", "admin", "ca", "csr"):
		return fakeCSR(stateDir, st, stdout, stderr)
	case eq(sub, "run", "--rm", "--no-deps", "-T", "server", "admin", "ca", "install", "/dev/stdin"):
		return fakeInstall(st, stdin, stdout, stderr)
	case eq(sub, "up", "-d", "--remove-orphans"):
		reconcile(st, project, compose)
		for _, svc := range compose.services {
			c := st.Containers[svc]
			switch {
			case c == nil:
				c = &fakeContainer{ID: st.newID(), Image: ctl.ImageID}
				st.Containers[svc] = c
			case c.State == "running" && svc == "server" && c.Image != ctl.ImageID:
				c.ID = st.newID()
			case c.State == "running":
				continue
			}
			c.State = "running"
			if svc == "server" {
				c.Image = ctl.ImageID
			}
		}
		return 0, true, nil
	case len(sub) >= 5 && eq(sub[:4], "exec", "-T", "server", "/agentmesh-server") && sub[4] == "admin":
		return fakeAdmin(ctl, st, sub[5:], stdout, stderr)
	case isLogs(sub, compose):
		sayln(stdout, "fake log line")
		return 0, false, nil
	}
	return unexpected(stderr, args)
}

// isLogs matches logs [--follow] --tail <n> <service>, with a service the file has.
func isLogs(sub []string, c fakeCompose) bool {
	if len(sub) > 0 && sub[0] == "logs" {
		sub = sub[1:]
		if len(sub) > 0 && sub[0] == "--follow" {
			sub = sub[1:]
		}
		if len(sub) == 3 && sub[0] == "--tail" {
			if _, err := strconv.Atoi(sub[1]); err == nil {
				return slices.Contains(c.services, sub[2])
			}
		}
	}
	return false
}

func fakePS(ctl fakeCtl, st *fakeState, stdout io.Writer) (int, bool, error) {
	names := make([]string, 0, len(st.Containers))
	for n := range st.Containers {
		names = append(names, n)
	}
	sort.Strings(names)
	var list []map[string]string
	for _, n := range names {
		c := st.Containers[n]
		list = append(list, map[string]string{"Service": n, "State": c.State, "ID": c.ID})
	}
	if ctl.PSArray {
		if list == nil {
			list = []map[string]string{}
		}
		b, err := json.Marshal(list)
		if err != nil {
			return 0, false, err
		}
		sayln(stdout, string(b))
		return 0, false, nil
	}
	for _, m := range list {
		b, err := json.Marshal(m)
		if err != nil {
			return 0, false, err
		}
		sayln(stdout, string(b))
	}
	return 0, false, nil
}

func fakeAdmin(ctl fakeCtl, st *fakeState, args []string, stdout, stderr io.Writer) (int, bool, error) {
	if c := st.Containers["server"]; c == nil || c.State != "running" {
		sayln(stderr, "Error: service \"server\" is not running")
		return 1, false, nil
	}
	if len(args) == 2 && args[0] == "create-human" {
		for _, h := range st.Humans {
			if h == args[1] {
				sayf(stdout, "%s already exists\n", args[1])
				return 0, false, nil
			}
		}
		st.Humans = append(st.Humans, args[1])
		sayf(stdout, "%s created\n", args[1])
		return 0, true, nil
	}
	if len(args) == 4 && args[0] == "users" && args[1] == "add" && args[2] == "-identity" {
		for _, u := range st.Users {
			if u == args[3] {
				sayln(stdout, "already present")
				return 0, false, nil
			}
		}
		st.Users = append(st.Users, args[3])
		sayln(stdout, "added")
		return 0, true, nil
	}
	sayln(stdout, strings.Join(args, " "))
	return ctl.AdminExit, false, nil
}

type fakeCompose struct {
	services []string
	volumes  []string
}

// parseCompose reads the service and volume names: a two-space-indented key of
// the top-level services: or volumes: section.
func parseCompose(path string) (fakeCompose, error) {
	b, err := atomicfile.Read(path)
	if err != nil {
		return fakeCompose{}, err
	}
	var c fakeCompose
	section := ""
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimRight(line, "\r")
		if line != "" && line[0] != ' ' && line[0] != '#' {
			section = strings.TrimSuffix(strings.TrimSpace(line), ":")
			continue
		}
		trimmed := strings.TrimSuffix(strings.TrimSpace(line), " {}") // "  pgdata: {}" is a volume entry
		if len(line) > 3 && strings.HasPrefix(line, "  ") && line[2] != ' ' && line[2] != '#' && strings.HasSuffix(trimmed, ":") {
			name := strings.TrimSuffix(trimmed, ":")
			switch section {
			case "services":
				c.services = append(c.services, name)
			case "volumes":
				c.volumes = append(c.volumes, name)
			}
		}
	}
	return c, nil
}

// reconcile removes containers of services the file lacks and creates the
// volumes it names.
func reconcile(st *fakeState, project string, c fakeCompose) {
	in := map[string]bool{}
	for _, s := range c.services {
		in[s] = true
	}
	for name := range st.Containers {
		if !in[name] {
			delete(st.Containers, name)
		}
	}
	for _, v := range c.volumes {
		st.addVolume(project + "_" + v)
	}
}

func fakeKey(st *fakeState) (*ecdsa.PrivateKey, error) {
	if len(st.Key) > 0 {
		k, err := x509.ParsePKCS8PrivateKey(st.Key)
		if err != nil {
			return nil, err
		}
		return k.(*ecdsa.PrivateKey), nil
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	st.Key, err = x509.MarshalPKCS8PrivateKey(k)
	return k, err
}

func fakeCSR(stateDir string, st *fakeState, stdout, stderr io.Writer) (int, bool, error) {
	env, err := atomicfile.Read(filepath.Join(stateDir, "server.env"))
	if err != nil {
		sayf(stderr, "fake docker: %v\n", err)
		return 1, false, nil
	}
	name := ""
	for _, line := range strings.Split(string(env), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "AGENTMESH_SERVER_INSTALLATION_NAME="); ok {
			name = strings.Trim(v, `'"`)
		}
	}
	if name == "" {
		sayln(stderr, "Error: installation_name is not set in server.env")
		return 1, false, nil
	}
	key, err := fakeKey(st)
	if err != nil {
		return 0, false, err
	}
	der, err := pki.NewRequest(key, name)
	if err != nil {
		sayf(stderr, "Error: %v\n", err)
		return 1, false, nil
	}
	_ = pem.Encode(stdout, &pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
	return 0, true, nil
}

func fakeInstall(st *fakeState, stdin []byte, stdout, stderr io.Writer) (int, bool, error) {
	cert, err := pki.ParseCertificatePEM(stdin)
	if err != nil {
		sayf(stderr, "Error: %v\n", err)
		return 1, false, nil
	}
	key, err := fakeKey(st)
	if err != nil {
		return 0, false, err
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(key.Public()) {
		sayln(stderr, "Error: the certificate's key is not the installation's key")
		return 2, true, nil
	}
	tp := pki.Thumbprint(cert.Raw)
	if st.Installed == tp {
		sayf(stdout, "unchanged %s\n", tp)
		return 0, true, nil
	}
	st.Installed = tp
	sayf(stdout, "installed %s\n", tp)
	return 0, true, nil
}

func sayln(w io.Writer, a ...any) { _, _ = fmt.Fprintln(w, a...) }

func sayf(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
