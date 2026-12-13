// Package fleetrevision tracks invalidation of immutable fleet read models.
package fleetrevision

import (
	"hash/maphash"
	"sync/atomic"
)

type Source interface{ FleetRevision(node string) uint64 }

func From(reader any) Source {
	if p, ok := reader.(interface{ FleetRevisions() Source }); ok {
		return p.FleetRevisions()
	}
	return nil
}

// Stripes bound memory independently of enrollment churn. A collision can
// only invalidate another node early; matching IDs are always keyed separately.
type Counters struct{ stripes [4096]atomic.Uint64 }

var seed = maphash.MakeSeed()

func (c *Counters) Changed(node string) {
	c.stripes[maphash.String(seed, node)%uint64(len(c.stripes))].Add(1)
}
func (c *Counters) FleetRevision(node string) uint64 {
	return c.stripes[maphash.String(seed, node)%uint64(len(c.stripes))].Load()
}
