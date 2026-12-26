package shapebundle

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/zmuxio/zmux-go"
	"github.com/zmuxio/zmux-go/carrier"
	"github.com/zmuxio/zmux-go/shaping"
	"github.com/zmuxio/zmux-go/shaping/bundle"
	"github.com/zmuxio/zmux-go/shaping/machine"
)

var errUncertifiedBudget = errors.New("budget does not certify the rate")

// Order is how a Profile resolves a carrier kind over several bundles,
// the first bundle given taking precedence.
type Order uint8

const (
	// ByLayer takes each bundle as a whole: a kind resolves to the first
	// bundle that lists it or bundle.DefaultKind, and to that bundle's entry for
	// it, falling back to its bundle.DefaultKind entry.
	ByLayer Order = iota
	// ByKind prefers a listed kind over DefaultKind: a kind resolves to
	// the first bundle that lists it, otherwise to the first bundle.DefaultKind
	// entry.
	ByKind
)

// ProfileOptions configure a Profile. The zero value is valid.
type ProfileOptions struct {
	// Order resolves kinds over the bundles.
	Order Order
	// NewSource is machine.Options.NewSource for candidates and direction budgets.
	// Use machine.ValueSource to wrap a rand.PCG or rand.ChaCha8 generator.
	NewSource func() machine.Source
}

// Profile is the entry of each carrier kind, resolved over one or more
// bundles, with the shapers of each entry made. It is immutable and safe
// for concurrent use.
type Profile struct {
	up, down  func() shaping.Budget
	direction func(zmux.Role) func() shaping.Budget
	entries   [256]*bundle.Entry
	compiled  [256]*machine.Compiled
	policies  [256]*zmux.ShapingPolicy
}

// NewProfile resolves every carrier kind over layers, the first taking
// precedence (nil layers are skipped), and compiles the candidate of each entry
// once, with a source of its own. If a rate-limited entry comes from a
// different layer, each direction's budget must certify that entry as well.
func NewProfile(o ProfileOptions, layers ...*bundle.Bundle) (*Profile, error) {
	p := &Profile{}
	opts := machine.Options{NewSource: o.NewSource}
	for i := range p.entries {
		p.entries[i] = resolve(o.Order, layers, zmux.CarrierKind(i))
	}
	made := map[*bundle.Entry]*machine.Compiled{}
	for i, e := range p.entries {
		if e == nil {
			continue
		}
		c, ok := made[e]
		if !ok {
			c = e.Candidate.Compile(opts)
			made[e] = c
		}
		p.compiled[i] = c
		p.policies[i] = c.Policy()
	}
	var err error
	p.up, err = p.directionBudget(layers, "up", opts)
	if err != nil {
		return nil, err
	}
	p.down, err = p.directionBudget(layers, "down", opts)
	if err != nil {
		return nil, err
	}
	// A session takes the budget of the direction its role sends; zmux-go
	// draws it by role from DirectionBudget when ShapingPolicy.Budget is nil.
	p.direction = func(r zmux.Role) func() shaping.Budget {
		switch r {
		case zmux.RoleClient:
			return p.up
		case zmux.RoleServer:
			return p.down
		default:
			return nil
		}
	}
	return p, nil
}

func (p *Profile) directionBudget(layers []*bundle.Bundle, dir string, opts machine.Options) (func() shaping.Budget, error) {
	for _, b := range layers {
		if b == nil {
			continue
		}
		draw := b.DirectionBudget(dir, opts)
		if draw == nil {
			continue
		}
		var certificate *shaping.Budget
		for i, policy := range p.policies {
			k := zmux.CarrierKind(i)
			if policy == nil || policy.Budget == nil || p.entries[i] == b.Entry(k) {
				continue
			}
			if certificate == nil {
				// The certificate is constant. Inspect it with a separate source
				// so validation never consumes a session's first budget draw.
				v := b.DirectionBudget(dir, machine.Options{})()
				certificate = &v
			}
			gate := policy.Budget()
			if certificate.MinGateRate == 0 || certificate.MinGateRate > gate.MinGateRate || certificate.RequiredGateWait < gate.RequiredGateWait {
				return nil, fmt.Errorf("shapebundle: %s %w for carrier %s", dir, errUncertifiedBudget, bundle.KindName(k))
			}
		}
		return draw, nil
	}
	return nil, nil //nolint:nilnil // No selected bundle provides a budget in this direction.
}

func resolveDefault(layers []*bundle.Bundle) *bundle.Entry {
	for _, b := range layers {
		if b == nil {
			continue
		}
		if e, ok := b.Default(); ok {
			return e
		}
	}
	return nil
}

func resolve(o Order, layers []*bundle.Bundle, k zmux.CarrierKind) *bundle.Entry {
	for _, b := range layers {
		if b == nil {
			continue
		}
		if e, ok := b.Lookup(k); ok {
			return e
		}
		if e, ok := b.Default(); ok && o == ByLayer {
			return e
		}
	}
	return resolveDefault(layers)
}

// Entry returns the entry resolved for k; nil if no bundle has one.
func (p *Profile) Entry(k zmux.CarrierKind) *bundle.Entry { return p.entries[k] }

// Shaper returns the Shaper of a pipe by its carrier kind; nil when the
// kind's entry has no definition.
func (p *Profile) Shaper(sp zmux.ShapedPipe) shaping.Shaper {
	if c := p.policies[sp.Carrier]; c != nil && c.Factory != nil {
		return c.Factory(sp)
	}
	return nil
}

// Factory returns p.Shaper as a zmux.ShaperFactory, for a
// zmux.ShapingPolicy's Factory.
func (p *Profile) Factory() zmux.ShaperFactory { return p.Shaper }

// Policy returns the local sending policy for zmux.Config.Shaping.Shaper or
// Conn.SetShaper. Each pipe uses its carrier's Shaper and handshakes use
// Handshake. The session budget is left to zmux-go: DirectionBudget gives the
// budget of the direction a role sends (up for RoleClient, down for
// RoleServer), each resolved from the first layer carrying that direction. The
// policy sets no Budget, so it never overrides that per-role selection. An
// unresolved or invalid role returns nil.
func (p *Profile) Policy(role zmux.Role) *zmux.ShapingPolicy {
	switch role {
	case zmux.RoleClient, zmux.RoleServer:
	default:
		return nil
	}
	return &zmux.ShapingPolicy{Factory: p.Shaper, Handshake: p.Handshake(), DirectionBudget: p.direction}
}

// Handshake returns the handshake shaper of the Profile, for
// zmux.ShapingPolicy.Handshake and the seal configurations: it picks the entry by
// HandshakeView.Kind; an empty kind or one without an entry takes bundle.DefaultKind.
func (p *Profile) Handshake() shaping.HandshakeShaper {
	byName := make(map[string]shaping.HandshakeShaper)
	handshake := func(k int) shaping.HandshakeShaper {
		if c := p.policies[k]; c != nil {
			return c.Handshake
		}
		return nil
	}
	for k := 1; k < len(p.policies); k++ {
		n := bundle.KindName(zmux.CarrierKind(k))
		if h := handshake(k); h != nil && n != bundle.DefaultKind {
			byName[n] = h
		}
	}
	def := handshake(0)
	return func(v *shaping.HandshakeView, u *shaping.UnitPlan) bool {
		h, ok := byName[v.Kind]
		if !ok {
			h = def
		}
		return h != nil && h(v, u)
	}
}

// ConnectionPolicy returns a new physical connection pool policy for k, nil
// when its entry has none (the pool's own logic). Each pool needs its own: a
// policy keeps per-member draws.
func (p *Profile) ConnectionPolicy(k zmux.CarrierKind) carrier.ConnectionPolicy {
	if c := p.compiled[k]; c != nil {
		return c.ConnectionPolicy()
	}
	return nil
}

// SessionGroup resolves the session part of k's pool profile into a session
// controller target over candidates; a target without members when k's entry
// has no pool profile.
func (p *Profile) SessionGroup(k zmux.CarrierKind, id zmux.GroupID, candidates []zmux.TargetCandidate) zmux.GroupTarget {
	if c := p.compiled[k]; c != nil {
		return c.SessionGroup(id, candidates)
	}
	return zmux.GroupTarget{ID: id}
}

// Switch holds the current Profile, so that sessions and connection pools made once
// follow a Profile replaced later. Its zero value holds none. It is safe
// for concurrent use.
type Switch struct {
	p atomic.Pointer[Profile]
}

// Store makes p the current Profile; nil: none.
func (s *Switch) Store(p *Profile) { s.p.Store(p) }

// Load returns the current Profile; nil if none.
func (s *Switch) Load() *Profile { return s.p.Load() }

// Factory returns a zmux.ShaperFactory that shapes each pipe by the
// Profile current when the pipe's first record is made. A pipe keeps its
// Shaper when the Profile is replaced later: to move the pipes of an open
// session over, call SetShaper with the new Profile's Policy for the session's
// local role after Store. Each pipe gets a new Shaper at its next record and
// the session's account carries over.
func (s *Switch) Factory() zmux.ShaperFactory {
	return func(sp zmux.ShapedPipe) shaping.Shaper {
		if p := s.p.Load(); p != nil {
			return p.Shaper(sp)
		}
		return nil
	}
}

// ConnectionPolicy returns a connection pool policy for k that decides by the
// policy of the current Profile, made anew for this pool when the Profile is
// replaced; with no Profile or no policy for k, it leaves the decision to the
// pool.
func (s *Switch) ConnectionPolicy(k zmux.CarrierKind) carrier.ConnectionPolicy {
	return &switchPolicy{s: s, k: k}
}

type switchPolicy struct {
	s     *Switch
	k     zmux.CarrierKind
	mu    sync.Mutex // a pool decides serially; this only guards misuse
	cur   *Profile
	inner carrier.ConnectionPolicy
}

func (sp *switchPolicy) Decide(v *carrier.ConnectionView, d *carrier.ConnectionDecision) error {
	p := sp.s.p.Load()
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if p != sp.cur {
		sp.cur, sp.inner = p, nil
		if p != nil {
			sp.inner = p.ConnectionPolicy(sp.k)
		}
	}
	if sp.inner == nil {
		return nil
	}
	return sp.inner.Decide(v, d)
}
