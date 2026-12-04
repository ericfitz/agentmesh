package deploy

import (
	"archive/tar"
	"bytes"
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/ericfitz/agentmesh/internal/atomicfile"
	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/pki/rootca"
)

// renewBefore is how much life an intermediate must have left to be reused.
const renewBefore = 30 * 24 * time.Hour

const (
	rootDirName         = "root"
	intermediateFile    = "intermediate.pem"
	rootCommonNameFmt   = "agentmesh-deploy %s root"
	installationNameFmt = "deploy-%s"
)

func (s state) rootDir() string { return s.path(rootDirName) }

// ensureRoot makes the root in <state dir>/root when there is none; it returns
// the root's thumbprint. A second call changes nothing.
func ensureRoot(s state, now time.Time) (thumbprint string, err error) {
	dir := s.rootDir()
	root, err := rootca.Root(dir)
	if err == nil {
		return pki.Thumbprint(root.Raw), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return rootca.Init(dir, fmt.Sprintf(rootCommonNameFmt, s.Name), 0, now, caRestrict)
}

// rootTar is the D6 stream: one entry, root.pem, mode 0444, the root
// certificate as PEM.
func rootTar(s state) ([]byte, error) {
	root, err := rootca.Root(s.rootDir())
	if err != nil {
		return nil, err
	}
	data := pki.EncodePEM("CERTIFICATE", root.Raw)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "root.pem", Mode: 0o444, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(data); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// storedIntermediate reads <state dir>/intermediate.pem; ok is false when it
// is absent.
func (s state) storedIntermediate() (cert *x509.Certificate, ok bool, err error) {
	b, err := atomicfile.Read(s.path(intermediateFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	c, err := pki.ParseCertificatePEM(b)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", s.path(intermediateFile), err)
	}
	return c, true, nil
}

// intermediateFresh is whether intermediate.pem exists, chains to the root and
// has more than 30 days left.
func (s state) intermediateFresh(now time.Time) bool {
	c, ok, err := s.storedIntermediate()
	if err != nil || !ok || !c.NotAfter.After(now.Add(renewBefore)) {
		return false
	}
	root, err := rootca.Root(s.rootDir())
	return err == nil && c.CheckSignatureFrom(root) == nil
}

// intermediate returns the certificate to install for the request csrPEM: the
// stored <state dir>/intermediate.pem when it is for the request's key and has
// more than 30 days left, else a new one signed by the root (sameInstallation
// true: the deployment may have lost its trust volume) and stored.
func intermediate(s state, csrPEM []byte, now time.Time) (certPEM []byte, signed bool, err error) {
	csr, err := pki.ParseRequestPEM(csrPEM)
	if err != nil {
		return nil, false, fmt.Errorf("the server's certificate request: %w", err)
	}
	stored, ok, err := s.storedIntermediate()
	if err != nil {
		return nil, false, err
	}
	root, err := rootca.Root(s.rootDir())
	if err != nil {
		return nil, false, err
	}
	if ok && stored.NotAfter.After(now.Add(renewBefore)) && stored.CheckSignatureFrom(root) == nil {
		if pub, isKey := stored.PublicKey.(interface{ Equal(crypto.PublicKey) bool }); isKey && pub.Equal(csr.PublicKey) {
			return pki.EncodePEM("CERTIFICATE", stored.Raw), false, nil
		}
	}
	cert, err := rootca.Sign(s.rootDir(), csr, 0, true, now, caReadKey)
	if err != nil {
		return nil, false, fmt.Errorf("signing the intermediate under %s: %w", filepath.Join(s.rootDir(), "root.pem"), err)
	}
	certPEM = pki.EncodePEM("CERTIFICATE", cert.Raw)
	if err := atomicfile.Write(s.path(intermediateFile), certPEM, 0o644); err != nil {
		return nil, false, err
	}
	return certPEM, true, nil
}
