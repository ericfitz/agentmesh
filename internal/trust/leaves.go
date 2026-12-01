package trust

import (
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	"github.com/ericfitz/agentmesh/internal/pki"
)

// leavesFile holds the leaf certificates that verified, PEM, concatenated. It
// is a cache (the server attaches the certificate of every leaf in a response,
// and keeps a leaf row while a stored message names it), so a leaf expired for
// more than expiredLeafGrace is dropped from it when KeepLeaf writes and is not
// returned by Material (issue #71, Eric 2026-11-30). A message signed by such a
// leaf still verifies: Verified.ValidAt compares the message time with the
// leaf's validity, not the clock. The file is discarded with the other derived
// files when the pin is replaced.
const leavesFile = "leaves.pem"

// expiredLeafGrace is how long past its "not after" a leaf stays cached; it
// matches the server's grace for deleting an expired leaf row.
const expiredLeafGrace = time.Hour

// now is the clock; tests replace it.
var now = time.Now

func leafExpired(c *x509.Certificate) bool {
	return now().After(c.NotAfter.Add(expiredLeafGrace))
}

// Material is everything held for the pin, read under one lock.
type Material struct {
	Pin           Pin
	Intermediates []*x509.Certificate
	Revoked       pki.Revocations
	Leaves        map[string]*x509.Certificate // by thumbprint
}

// Leaf returns the kept leaf with that thumbprint, or nil. It lets a Material
// satisfy a verifier's leaf cache without this package importing it.
func (m Material) Leaf(thumbprint string) *x509.Certificate { return m.Leaves[thumbprint] }

// Material reads the pin, the kept intermediates, the kept revocations and the
// kept leaves under one lock; pinned is false (and nothing else is set) when
// there is no pin. A leaves file that does not parse is an error naming it.
func (s Store) Material() (m Material, pinned bool, err error) {
	err = s.read(func() error {
		pin, ok, e := s.pin()
		if e != nil || !ok {
			return e
		}
		m.Pin = pin
		if m.Intermediates, e = s.heldIntermediates(pin); e != nil {
			return e
		}
		if m.Revoked, e = s.heldRevocations(pin); e != nil {
			return e
		}
		leaves, e := s.heldLeaves()
		if e != nil {
			return e
		}
		m.Leaves = make(map[string]*x509.Certificate, len(leaves))
		for _, c := range leaves {
			if leafExpired(c) {
				continue
			}
			m.Leaves[pki.Thumbprint(c.Raw)] = c
		}
		pinned = true
		return nil
	})
	if err != nil || !pinned {
		return Material{}, false, err
	}
	return m, true, nil
}

func (s Store) heldLeaves() ([]*x509.Certificate, error) {
	b, err := s.readFile(leavesFile)
	if err != nil || b == nil {
		return nil, err
	}
	cs, err := parseCertsPEM(b)
	if err != nil {
		return nil, fmt.Errorf("trust: %s is corrupt (delete it to rebuild the cache): %w", s.path(leavesFile), err)
	}
	if len(cs) == 0 && len(b) > 0 {
		return nil, fmt.Errorf("trust: %s holds no certificate (delete it to rebuild the cache)", s.path(leavesFile))
	}
	return cs, nil
}

// KeepLeaf adds a leaf certificate that verified to leaves.pem; one already
// held is not written again. With no pin it is an error and nothing is written.
// The pin is read under the lock but the leaf was verified before it: if the
// pin changed in between, a leaf of the old root may be kept. That is harmless:
// every reader verifies a held leaf against the current pin again.
func (s Store) KeepLeaf(c *x509.Certificate) error {
	if c == nil {
		return errors.New("trust: no leaf certificate to keep")
	}
	err := s.withLock(false, func() error {
		_, ok, e := s.pin()
		if e != nil {
			return e
		}
		if !ok {
			return errors.New("trust: no pinned root; a leaf is kept only for a pin")
		}
		held, e := s.heldLeaves()
		if e != nil {
			return e
		}
		kept := make([]*x509.Certificate, 0, len(held)+1)
		have := false
		for _, h := range held {
			if leafExpired(h) {
				continue
			}
			have = have || h.Equal(c)
			kept = append(kept, h)
		}
		if !have && !leafExpired(c) {
			kept = append(kept, c)
		} else if len(kept) == len(held) {
			return nil // nothing to add and nothing to prune: no write
		}
		return s.writeFile(leavesFile, encodeCertsPEM(kept))
	})
	if errors.Is(err, errNoDir) {
		return fmt.Errorf("trust: no pinned root in %s; a leaf is kept only for a pin", s.Dir)
	}
	return err
}
