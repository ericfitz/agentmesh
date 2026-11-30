package client

import (
	"fmt"
	"strconv"
	"sync"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/provenance"
)

// maxLoggedDrops bounds the drops remembered for the once-per-message rule;
// past it the memory is cleared, so a very long run may repeat a line.
const maxLoggedDrops = 8192

var (
	loggedMu    sync.Mutex
	loggedDrops = map[string]struct{}{}
)

// firstDrop reports whether this process has not yet logged the drop of the
// message under key (Plan ruling 22).
func firstDrop(key string) bool {
	loggedMu.Lock()
	defer loggedMu.Unlock()
	if _, ok := loggedDrops[key]; ok {
		return false
	}
	if len(loggedDrops) >= maxLoggedDrops {
		clear(loggedDrops)
	}
	loggedDrops[key] = struct{}{}
	return true
}

// logDrop writes one line to <data dir>/logs/provenance.log the first time this
// process drops the message m (the delivered one) for reason: the profile, the
// channel as delivered, the seq, the reason and the leaf thumbprint the blob
// names, never the content (spec 4.12).
func (b *trustBus) logDrop(m bus.Message, reason provenance.Reason) {
	key := b.store.Dir + "\x00" + m.Channel + "\x00" + strconv.FormatInt(m.Seq, 10) + "\x00" + string(reason)
	if !firstDrop(key) {
		return
	}
	appendLog(b.dataDir, "provenance.log", fmt.Sprintf("profile %s: dropped message %d on channel %q: %s (leaf %s)",
		b.profile, m.Seq, m.Channel, reason, provenance.Thumbprint(m.Signed)))
}
