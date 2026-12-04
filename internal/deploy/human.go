package deploy

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"os"

	"golang.org/x/crypto/bcrypt"
)

const (
	dexPasswordFile = "dex-password"
	dexBcryptCost   = 10
)

// ensureHuman makes the Dex password (dex-password, owner-only, 24 hex
// characters) and its bcrypt hash when o has a human and no hash; it returns o
// with DexHash set. Second run: the hash is recorded, so nothing is made. After
// a failed run: a password file left without a recorded hash is replaced, since
// the hash is the only thing that has to match it.
func ensureHuman(s state, o options) (options, error) {
	if o.Human == "" || o.DexHash != "" {
		return o, nil
	}
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return o, err
	}
	pw := hex.EncodeToString(b[:])
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), dexBcryptCost)
	if err != nil {
		return o, err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return o, err
	}
	if err := writeSecret(s.path(dexPasswordFile), []byte(pw)); err != nil {
		return o, err
	}
	o.DexHash = string(hash)
	return o, nil
}

// dexTar is the D7 stream: one entry, config.yaml, mode 0444.
func dexTar(dexYAML []byte) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "config.yaml", Mode: 0o444, Size: int64(len(dexYAML)), Typeflag: tar.TypeReg}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(dexYAML); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
