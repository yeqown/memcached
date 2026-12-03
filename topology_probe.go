package memcached

import (
	"context"
	"log"
	"time"
)

// probeLoop periodically versions each member through its own pool and updates
// routing eligibility from the results. It runs independently of resolver refresh.
func (t *topology) probeLoop(ctx context.Context) {
	ticker := time.NewTicker(t.probeInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Printf("topology: probe loop exiting: %v", ctx.Err())
			return
		case <-ticker.C:
			if t.closed.Load() {
				return
			}
			t.probeOnce(ctx)
		}
	}
}

func (t *topology) probeOnce(ctx context.Context) {
	nodes, err := t.allNodes()
	if err != nil {
		return
	}
	for _, n := range nodes {
		if n == nil {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := n.probe(probeCtx, t.probeWriteTimeout, t.probeReadTimeout, t.probeEnableUDP)
		cancel()
		if ctx.Err() != nil {
			return
		}
		t.recordProbeResult(n, err)
	}
}

// recordProbeResult updates a node's consecutive failure count and rebuilds the
// eligible routing candidate list. Nodes that left membership are ignored.
func (t *topology) recordProbeResult(n *node, err error) {
	if n == nil || n.addr == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed.Load() {
		return
	}
	current := t.nodes[*n.addr]
	if current != n {
		return
	}

	eligibilityChanged := false
	if err == nil {
		eligibilityChanged = !n.eligible
		n.probeFailures = 0
		n.eligible = true
	} else {
		n.probeFailures++
		if n.probeFailures >= t.probeFailureThreshold && n.eligible {
			n.eligible = false
			eligibilityChanged = true
		}
	}
	if eligibilityChanged {
		t.rebuildEligibleLocked()
	}
}
