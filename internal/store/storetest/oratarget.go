package storetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sijms/go-ora/v2/network"
)

// BindingFile is the machine-wide binding's name in the keys directory
// (Task 3; ADR 0002): the authority for the bound database's id and the
// wallet's provenance. It is not a secret, and programs read it; agents do not.
const BindingFile = "agentmesh-adb-binding.json"

// SnapRootName is the wallet snapshot root's name in the keys directory.
const SnapRootName = ".agentmesh-wallet-snap"

// snapMaxAge is the age past which a snapshot left by a killed process is
// swept (a run lasts less: Task 8's StaleAfter is 4 hours).
const snapMaxAge = 24 * time.Hour

// OracleTarget is what CheckTarget checks a connection against. KeysDir is
// the directory LoadOracleTarget was given; AdbOCID, WalletAdbOCID and
// WalletSHA256 come from the machine-wide binding alone; WalletDir and Connect
// from the copy (.local/test-db.json, key oracle); IdentityAttr,
// IdentityValue and CloudIDChecked from the copy too, and only when its
// account_adb_ocid is the binding's adb_ocid. DBName is filled only by
// adbsetup, on the account's first run.
type OracleTarget struct {
	KeysDir, AdbOCID, WalletAdbOCID, WalletSHA256, WalletDir, Connect, DBName, IdentityAttr, IdentityValue string
	CloudIDChecked                                                                                         bool
}

// IdentityAttrs are the SYS_CONTEXT('USERENV', ...) attributes an identity
// may be recorded under, in the order the first run tries them.
var IdentityAttrs = [3]string{"CON_NAME", "DB_UNIQUE_NAME", "DB_NAME"}

// binding is the machine-wide binding file's form.
type binding struct {
	OCIRegion       string `json:"oci_region"`
	TenancyOCID     string `json:"tenancy_ocid"`
	CompartmentOCID string `json:"compartment_ocid"`
	AdbOCID         string `json:"adb_ocid"`
	WalletAdbOCID   string `json:"wallet_adb_ocid"`
	WalletSHA256    string `json:"wallet_sha256"`
}

// secureFile refuses a path that is missing, a symlink, not a regular file,
// not of mode 0600 or not the caller's, naming it.
func secureFile(path string) error {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("storetest: %s does not exist", path)
	case err != nil:
		return fmt.Errorf("storetest: %s cannot be read: %w", path, errors.Unwrap(err))
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("storetest: %s is a symlink", path)
	case !fi.Mode().IsRegular():
		return fmt.Errorf("storetest: %s is not a regular file", path)
	case fi.Mode().Perm() != 0o600:
		return fmt.Errorf("storetest: %s has mode %o, want 600", path, fi.Mode().Perm())
	case fileUID(fi) != os.Getuid():
		return fmt.Errorf("storetest: %s is not owned by the caller", path)
	}
	return nil
}

func fileUID(fi os.FileInfo) int {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid)
	}
	return -1
}

// readBinding reads and checks the machine-wide binding by the provisioning
// script's rules: an unknown key, a field that is not a string, and a missing
// or empty field are refused, naming the file.
func readBinding(keysDir string) (binding, error) {
	path := filepath.Join(keysDir, BindingFile)
	if err := secureFile(path); err != nil {
		return binding{}, err
	}
	raw, err := os.ReadFile(path) //nolint:gosec // a fixed name in the keys directory
	if err != nil {
		return binding{}, fmt.Errorf("storetest: read %s: %w", path, errors.Unwrap(err))
	}
	var b binding
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return binding{}, fmt.Errorf("storetest: %s holds an unknown key or a field that is not a string", path)
	}
	if dec.More() {
		return binding{}, fmt.Errorf("storetest: %s holds more than one JSON value", path)
	}
	for k, v := range map[string]string{
		"oci_region": b.OCIRegion, "tenancy_ocid": b.TenancyOCID, "compartment_ocid": b.CompartmentOCID,
		"adb_ocid": b.AdbOCID, "wallet_adb_ocid": b.WalletAdbOCID, "wallet_sha256": b.WalletSHA256,
	} {
		if v == "" {
			return binding{}, fmt.Errorf("storetest: %s: %s is missing or empty", path, k)
		}
	}
	return b, nil
}

// ReadCopy reads the copy .local/test-db.json under localDir: a regular file,
// no symlink, in a directory that is no symlink, holding one JSON object.
// It returns the whole object and its oracle member (empty when absent).
func ReadCopy(localDir string) (top map[string]json.RawMessage, oracle map[string]json.RawMessage, err error) {
	if fi, err := os.Lstat(localDir); err != nil || fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return nil, nil, fmt.Errorf("storetest: %s is missing, a symlink or not a directory", localDir)
	}
	path := filepath.Join(localDir, "test-db.json")
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]json.RawMessage{}, map[string]json.RawMessage{}, nil
	}
	if err != nil || fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("storetest: %s is a symlink or not a regular file", path)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // a fixed name under the checkout's .local/
	if err != nil {
		return nil, nil, fmt.Errorf("storetest: read %s: %w", path, errors.Unwrap(err))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&top); err != nil || top == nil || dec.More() {
		return nil, nil, fmt.Errorf("storetest: %s is not exactly one JSON object", path)
	}
	oracle = map[string]json.RawMessage{}
	if o, ok := top["oracle"]; ok {
		if err := json.Unmarshal(o, &oracle); err != nil || oracle == nil {
			return nil, nil, fmt.Errorf("storetest: %s: oracle is not a JSON object", path)
		}
	}
	return top, oracle, nil
}

// CopyString returns a string member of the copy's oracle object; a member
// that is present and not a string is an error naming the key.
func CopyString(oracle map[string]json.RawMessage, key string) (string, error) {
	raw, ok := oracle[key]
	if !ok {
		return "", nil
	}
	var s string
	if string(raw) == "null" || json.Unmarshal(raw, &s) != nil {
		return "", fmt.Errorf("storetest: the copy's oracle.%s is not a string", key)
	}
	return s, nil
}

// CopyBool returns a boolean member of the copy's oracle object.
func CopyBool(oracle map[string]json.RawMessage, key string) (bool, error) {
	raw, ok := oracle[key]
	if !ok {
		return false, nil
	}
	var b bool
	if string(raw) == "null" || json.Unmarshal(raw, &b) != nil {
		return false, fmt.Errorf("storetest: the copy's oracle.%s is not a boolean", key)
	}
	return b, nil
}

// LoadOracleTarget is the one loader adbsetup, dbreset and the harness use.
// It reads the machine-wide binding in keysDir (refused when missing, a
// symlink, not of mode 600, not the caller's, or holding an unknown key or an
// empty field, naming the file) and the copy in localDir. The identity keys
// are loaded only when the copy's account_adb_ocid is the binding's adb_ocid:
// keys recorded for another database count as absent. DBName is left empty.
func LoadOracleTarget(keysDir, localDir string) (OracleTarget, error) {
	b, err := readBinding(keysDir)
	if err != nil {
		return OracleTarget{}, err
	}
	_, o, err := ReadCopy(localDir)
	if err != nil {
		return OracleTarget{}, err
	}
	t := OracleTarget{KeysDir: keysDir, AdbOCID: b.AdbOCID, WalletAdbOCID: b.WalletAdbOCID, WalletSHA256: b.WalletSHA256}
	if t.WalletDir, err = CopyString(o, "wallet_dir"); err != nil {
		return OracleTarget{}, err
	}
	if t.Connect, err = CopyString(o, "connect"); err != nil {
		return OracleTarget{}, err
	}
	acct, err := CopyString(o, "account_adb_ocid")
	if err != nil {
		return OracleTarget{}, err
	}
	if acct != "" && acct == b.AdbOCID {
		if t.IdentityAttr, err = CopyString(o, "identity_attr"); err != nil {
			return OracleTarget{}, err
		}
		if t.IdentityValue, err = CopyString(o, "identity_value"); err != nil {
			return OracleTarget{}, err
		}
		if t.CloudIDChecked, err = CopyBool(o, "cloud_identity_checked"); err != nil {
			return OracleTarget{}, err
		}
		switch {
		case (t.IdentityAttr == "") != (t.IdentityValue == ""):
			return OracleTarget{}, errors.New("storetest: the copy's identity record is incomplete (identity_attr and identity_value must both be set); run the provisioning script")
		case t.IdentityAttr != "" && attrIndex(t.IdentityAttr) < 0:
			return OracleTarget{}, fmt.Errorf("storetest: the copy's oracle.identity_attr is not one of %s", strings.Join(IdentityAttrs[:], ", "))
		}
	}
	return t, nil
}

// WalletDigest is the wallet's provenance digest of Task 3: for every regular
// file under dir one line "./<path> <hex SHA-256>\n", the lines sorted by path
// in byte order, and the hex SHA-256 of those lines. A directory with no file
// has no digest.
func WalletDigest(dir string) (string, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			paths = append(paths, "./"+filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("storetest: could not list the wallet files in %s", dir)
	}
	if len(paths) == 0 {
		return "", fmt.Errorf("storetest: the wallet directory %s holds no file", dir)
	}
	sort.Strings(paths)
	var manifest bytes.Buffer
	for _, p := range paths {
		f, err := os.Open(filepath.Join(dir, p[2:])) //nolint:gosec // a file of the wallet being digested
		if err != nil {
			return "", fmt.Errorf("storetest: could not hash the wallet file %s", p[2:])
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		_ = f.Close()
		if err != nil {
			return "", fmt.Errorf("storetest: could not hash the wallet file %s", p[2:])
		}
		fmt.Fprintf(&manifest, "%s %x\n", p, h.Sum(nil))
	}
	return fmt.Sprintf("%x", sha256.Sum256(manifest.Bytes())), nil
}

// walletName is Task 3's rule for a wallet entry: a plain name.
var walletName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// snapshotCopyHook, when set (tests only), runs after each file is copied.
var snapshotCopyHook func(name string)

// checkSnapRoot is the snapshot root's rule: a directory, not a symlink, the
// caller's (uid), of mode exactly 0700.
func checkSnapRoot(root string, fi os.FileInfo, uid int) error {
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("storetest: the wallet snapshot root %s is a symlink", root)
	case !fi.IsDir():
		return fmt.Errorf("storetest: the wallet snapshot root %s is not a directory", root)
	case fileUID(fi) != uid:
		return fmt.Errorf("storetest: the wallet snapshot root %s is not owned by the caller", root)
	case fi.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0o700:
		return fmt.Errorf("storetest: the wallet snapshot root %s has mode %o, want 700", root, fi.Mode().Perm())
	}
	return nil
}

// SnapshotWallet copies the wallet in walletDir into a new private directory
// under <keysDir>/.agentmesh-wallet-snap/ (mode 0700, files 0600), so the
// bytes verified are the bytes dialed with. The root is made when missing and
// checked on every call (a directory, not a symlink, the caller's, mode
// 0700); a root that fails is refused, naming it, before anything is swept or
// copied, and never repaired. Creation, copies and removals go through an
// os.Root opened on the checked directory. Snapshots older than 24 hours are
// swept first (directories named snap-* only; nothing is followed). Only
// regular files with plain names are copied, each opened without following
// a symlink; any other entry is refused, naming it. remove deletes the
// snapshot; a second call is no error.
func SnapshotWallet(keysDir, walletDir string) (dir string, remove func() error, err error) {
	root := filepath.Join(keysDir, SnapRootName)
	if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", nil, fmt.Errorf("storetest: could not make the wallet snapshot root %s", root)
	}
	fi, err := os.Lstat(root)
	if err != nil {
		return "", nil, fmt.Errorf("storetest: the wallet snapshot root %s cannot be read", root)
	}
	if err := checkSnapRoot(root, fi, os.Getuid()); err != nil {
		return "", nil, err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return "", nil, fmt.Errorf("storetest: could not open the wallet snapshot root %s", root)
	}
	if rfi, err := r.Stat("."); err != nil || !os.SameFile(fi, rfi) {
		_ = r.Close()
		return "", nil, fmt.Errorf("storetest: the wallet snapshot root %s changed while it was opened", root)
	}
	sweepSnapshots(r)

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		_ = r.Close()
		return "", nil, fmt.Errorf("storetest: crypto/rand: %w", err)
	}
	name := "snap-" + hex.EncodeToString(rnd[:])
	if err := r.Mkdir(name, 0o700); err != nil {
		_ = r.Close()
		return "", nil, fmt.Errorf("storetest: could not make a wallet snapshot under %s", root)
	}
	var once sync.Once
	var rmErr error
	remove = func() error {
		once.Do(func() {
			rmErr = r.RemoveAll(name)
			if cerr := r.Close(); rmErr == nil {
				rmErr = cerr
			}
		})
		return rmErr
	}
	if err := copyWallet(r, name, walletDir); err != nil {
		_ = remove()
		return "", nil, err
	}
	return filepath.Join(root, name), remove, nil
}

// sweepSnapshots removes, through r, the snap-* directories older than
// snapMaxAge. Symlinks, files and other names are left as they are.
func sweepSnapshots(r *os.Root) {
	d, err := r.Open(".")
	if err != nil {
		return
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return
	}
	for _, n := range names {
		if !strings.HasPrefix(n, "snap-") {
			continue
		}
		fi, err := r.Lstat(n)
		if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 || time.Since(fi.ModTime()) <= snapMaxAge {
			continue
		}
		_ = r.RemoveAll(n)
	}
}

func copyWallet(r *os.Root, snap, walletDir string) error {
	fi, err := os.Lstat(walletDir)
	if err != nil || fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("storetest: the wallet directory %s is missing, a symlink or not a directory", walletDir)
	}
	entries, err := os.ReadDir(walletDir)
	if err != nil {
		return fmt.Errorf("storetest: could not list the wallet directory %s", walletDir)
	}
	if len(entries) == 0 {
		return fmt.Errorf("storetest: the wallet directory %s holds no file", walletDir)
	}
	for _, e := range entries {
		n := e.Name()
		if !walletName.MatchString(n) || strings.HasPrefix(n, ".") || !e.Type().IsRegular() {
			return fmt.Errorf("storetest: the wallet directory %s holds an unexpected entry %q (only regular files with plain names)", walletDir, n)
		}
		if err := copyWalletFile(r, filepath.Join(snap, n), filepath.Join(walletDir, n)); err != nil {
			return err
		}
		if snapshotCopyHook != nil {
			snapshotCopyHook(n)
		}
	}
	return nil
}

func copyWalletFile(r *os.Root, dst, src string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // a wallet file, opened without following a link
	if err != nil {
		return fmt.Errorf("storetest: could not open the wallet file %s", src)
	}
	defer func() { _ = in.Close() }()
	if st, err := in.Stat(); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("storetest: the wallet file %s is not a regular file", src)
	}
	out, err := r.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("storetest: could not write the wallet snapshot file %s", filepath.Base(dst))
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("storetest: could not copy the wallet file %s", src)
	}
	return nil
}

// Dialer opens a pool for walletDir (a verified snapshot) and descriptor
// (resolved from it). It holds the user and the password, which CheckTarget
// never sees, and resolves nothing itself.
type Dialer func(ctx context.Context, walletDir, descriptor string) (*sql.DB, error)

// TargetCheck is a passed check: Conn is the pinned session, on which the
// caller sends every privileged statement and nothing else; WalletDir and
// Descriptor name the snapshot and the descriptor dialed; IdentityAttr and
// IdentityValue are the identity the session matched; CloudIDChecked says
// whether the database's cloud id was read and equals the bound id. Close
// closes the session and the pool, then removes the snapshot.
type TargetCheck struct {
	Conn                                               *sql.Conn
	Close                                              func() error
	WalletDir, Descriptor, IdentityAttr, IdentityValue string
	CloudIDChecked                                     bool
}

// TargetRefusedError is a refusal made before dialing: no credential was offered.
type TargetRefusedError struct{ Err error }

func (e *TargetRefusedError) Error() string { return e.Err.Error() }
func (e *TargetRefusedError) Unwrap() error { return e.Err }

// IsTargetRefused reports whether err is a refusal made before dialing.
func IsTargetRefused(err error) bool {
	var r *TargetRefusedError
	return errors.As(err, &r)
}

// DialError is the failure of the dial itself (the login included): no
// identity query was sent.
type DialError struct{ Err error }

func (e *DialError) Error() string { return e.Err.Error() }
func (e *DialError) Unwrap() error { return e.Err }

// IsDialError reports whether err is a failure of CheckTarget's dial.
func IsDialError(err error) bool {
	var d *DialError
	return errors.As(err, &d)
}

func refuse(format string, args ...any) error {
	return &TargetRefusedError{Err: fmt.Errorf("storetest: target check: "+format, args...)}
}

// The identity queries, the first statements on a checked session.
const (
	qCloudID  = "SELECT JSON_VALUE(cloud_identity, '$.DATABASE_OCID') FROM v$pdbs"
	qIdentity = "SELECT SYS_CONTEXT('USERENV', 'CON_NAME'), SYS_CONTEXT('USERENV', 'DB_UNIQUE_NAME'), SYS_CONTEXT('USERENV', 'DB_NAME') FROM dual"
)

// CheckTarget is the one target check of adbsetup, dbreset and the harness's
// Oracle admin. Before dialing: the bound ids, the wallet's provenance, the
// alias (connect must equal t.Connect) and an identity to check (recorded, or
// t.DBName on the first run); then a private snapshot of the wallet whose
// digest must equal the binding's, and the alias resolved from the snapshot.
// dial is called at most once, with the snapshot and the descriptor; the pool
// is capped at one connection and one session is pinned, on which the
// identity queries are the first statements: the cloud id, where the database
// tells it, must equal the bound id, and the identity attribute must match.
// On a refusal whatever was opened is closed and the snapshot removed.
func CheckTarget(ctx context.Context, t OracleTarget, connect string, dial Dialer) (TargetCheck, error) {
	switch {
	case t.KeysDir == "" || t.AdbOCID == "" || t.WalletSHA256 == "":
		return TargetCheck{}, refuse("no machine-wide binding was loaded")
	case t.WalletAdbOCID != t.AdbOCID:
		return TargetCheck{}, refuse("the wallet was generated for another database than the binding's adb_ocid; run the provisioning script")
	case connect == "" || connect != t.Connect:
		return TargetCheck{}, refuse("the alias to dial is not the recorded connect alias")
	case t.IdentityAttr == "" && t.DBName == "":
		return TargetCheck{}, refuse("no identity is recorded for this database; run the provisioning script")
	case t.IdentityAttr != "" && attrIndex(t.IdentityAttr) < 0:
		return TargetCheck{}, refuse("the recorded identity_attr is not one of %s", strings.Join(IdentityAttrs[:], ", "))
	case t.WalletDir == "":
		return TargetCheck{}, refuse("no wallet directory is recorded")
	}
	snap, remove, err := SnapshotWallet(t.KeysDir, t.WalletDir)
	if err != nil {
		return TargetCheck{}, &TargetRefusedError{Err: err}
	}
	sum, err := WalletDigest(snap)
	if err != nil || sum != t.WalletSHA256 {
		_ = remove()
		return TargetCheck{}, refuse("the wallet's digest is not the binding's wallet_sha256; run the provisioning script")
	}
	desc, err := ResolveAlias(snap, connect)
	if err != nil {
		_ = remove()
		return TargetCheck{}, &TargetRefusedError{Err: err}
	}
	db, err := dial(ctx, snap, desc)
	if err != nil {
		_ = remove()
		return TargetCheck{}, &DialError{Err: dialFailure(err)}
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		_ = remove()
		return TargetCheck{}, &DialError{Err: dialFailure(err)}
	}
	var once sync.Once
	var closeErr error
	closeAll := func() error {
		once.Do(func() {
			cerr := conn.Close()
			derr := db.Close()
			rerr := remove()
			closeErr = errors.Join(derr, rerr)
			_ = cerr
		})
		return closeErr
	}
	attr, val, cloud, err := checkIdentity(ctx, conn, t)
	if err != nil {
		_ = closeAll()
		return TargetCheck{}, err
	}
	return TargetCheck{Conn: conn, Close: closeAll, WalletDir: snap, Descriptor: desc,
		IdentityAttr: attr, IdentityValue: val, CloudIDChecked: cloud}, nil
}

// dialFailure names a failed dial by its class or its database code, never by
// the network error's text, which may name the host or an address; the cause
// stays wrapped for errors.Is and errors.As.
func dialFailure(err error) error {
	var oe *network.OracleError
	if errors.As(err, &oe) {
		return &describedError{text: fmt.Sprintf("storetest: dial: ORA-%05d", oe.ErrCode), err: err}
	}
	return &describedError{text: "storetest: dial: no database code (network, TLS, wallet or listener)", err: err}
}

func attrIndex(attr string) int {
	for i, a := range IdentityAttrs {
		if a == attr {
			return i
		}
	}
	return -1
}

// checkIdentity runs the identity queries on conn. The cloud id's rule: a
// read that answers ORA-00942 or ORA-01031, or returns no value, counts as
// unavailable only while t.CloudIDChecked is false; any other error, and a
// value other than the bound id, is a refusal.
func checkIdentity(ctx context.Context, conn *sql.Conn, t OracleTarget) (attr, val string, cloudChecked bool, err error) {
	var cloud sql.NullString
	err = conn.QueryRowContext(ctx, qCloudID).Scan(&cloud)
	unavailable := false
	var oe *network.OracleError
	switch {
	case err == nil && cloud.Valid && cloud.String != "":
		if !strings.EqualFold(cloud.String, t.AdbOCID) {
			return "", "", false, fmt.Errorf("storetest: target check: the database's cloud id is not the binding's adb_ocid")
		}
		cloudChecked = true
	case err == nil, errors.Is(err, sql.ErrNoRows):
		unavailable = true
	case errors.As(err, &oe) && (oe.ErrCode == 942 || oe.ErrCode == 1031):
		unavailable = true
	default:
		return "", "", false, DescribeError("storetest: target check: read the cloud id", err)
	}
	if unavailable && t.CloudIDChecked {
		return "", "", false, errors.New("storetest: target check: the cloud id, recorded as readable on this database, cannot be read")
	}
	var v [3]sql.NullString
	if err := conn.QueryRowContext(ctx, qIdentity).Scan(&v[0], &v[1], &v[2]); err != nil {
		return "", "", false, DescribeError("storetest: target check: read the identity attributes", err)
	}
	vals := [3]string{v[0].String, v[1].String, v[2].String}
	if t.IdentityAttr != "" {
		got := vals[attrIndex(t.IdentityAttr)]
		if got != t.IdentityValue {
			return "", "", false, fmt.Errorf("storetest: target check: %s is %s, not the recorded identity_value %s", t.IdentityAttr, strconv.Quote(got), strconv.Quote(t.IdentityValue))
		}
		return t.IdentityAttr, got, cloudChecked, nil
	}
	attr, val, err = ChooseIdentityAttr(vals, t.DBName)
	if err != nil {
		return "", "", false, err
	}
	return attr, val, cloudChecked, nil
}

// ChooseIdentityAttr picks, on the account's first run, the first of
// CON_NAME, DB_UNIQUE_NAME and DB_NAME (values in that order) whose value
// equals dbName or ends with "_" and dbName, case ignored. A value that only
// contains the name does not count; none is an error naming the three.
func ChooseIdentityAttr(vals [3]string, dbName string) (attr, val string, err error) {
	want := strings.ToLower(dbName)
	if want != "" {
		for i, v := range vals {
			lv := strings.ToLower(v)
			if lv == want || strings.HasSuffix(lv, "_"+want) {
				return IdentityAttrs[i], v, nil
			}
		}
	}
	return "", "", fmt.Errorf("storetest: target check: none of SYS_CONTEXT('USERENV', ...) %s is the database name of .local/test-adb.json", strings.Join(IdentityAttrs[:], ", "))
}

// AdminLoginStatus is the one classification of a refusal of ADMIN's login,
// for adbsetup and dbreset --as-admin: 6 for ORA-01017, 7 for ORA-28000,
// ORA-28001 and ORA-28002, 0 for anything else, nil included. Given
// OnceConnector's *SecondConnectError it classifies First.
func AdminLoginStatus(err error) int {
	var sce *SecondConnectError
	if errors.As(err, &sce) {
		err = sce.First
	}
	var oe *network.OracleError
	if err == nil || !errors.As(err, &oe) {
		return 0
	}
	switch oe.ErrCode {
	case 1017:
		return 6
	case 28000, 28001, 28002:
		return 7
	}
	return 0
}

// NoLoginAnswered is the one predicate of status 3, for both tools: given a
// dial's error, it reports whether the failure came before any login was
// answered: no database code at all (a network, TLS or wallet failure,
// driver.ErrBadConn among them) or a listener's or transport's code
// (ORA-125xx). Given a *SecondConnectError it judges First; a nil First (the
// first login passed) is never status 3.
func NoLoginAnswered(err error) bool {
	var sce *SecondConnectError
	if errors.As(err, &sce) {
		err = sce.First
	}
	if err == nil {
		return false
	}
	var oe *network.OracleError
	if !errors.As(err, &oe) {
		return true
	}
	return oe.ErrCode/100 == 125
}
