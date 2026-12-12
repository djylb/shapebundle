package shapebundle

import (
	"sync"
	"testing"
	"time"

	"github.com/zmuxio/zmux-go"
	"github.com/zmuxio/zmux-go/carrier"
	"github.com/zmuxio/zmux-go/shaping"
	"github.com/zmuxio/zmux-go/shaping/bundle"
)

func mustParse(t testing.TB, s string) *bundle.Bundle {
	t.Helper()
	b, err := bundle.Parse([]byte(s), bundle.ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestProfileSingle(t *testing.T) {
	b := mustParse(t, bundleJSON(""))
	p, err := NewProfile(ProfileOptions{}, b)
	if err != nil {
		t.Fatal(err)
	}
	policy := p.Policy(zmux.RoleClient)
	if policy == nil {
		t.Fatal("nil policy for client role")
	}
	for _, c := range []struct {
		k      zmux.CarrierKind
		shaped bool
	}{
		{k: zmux.CarrierWebSocket, shaped: true},
		{k: zmux.CarrierQUIC, shaped: true},
		{k: zmux.CarrierSplit, shaped: false},
		{k: zmux.CarrierHTTP3, shaped: true},
		{k: 0, shaped: true},
	} {
		if got := policy.Factory(zmux.ShapedPipe{PipeID: 1, Carrier: c.k}) != nil; got != c.shaped {
			t.Errorf("kind %d: shaped %v", c.k, got)
		}
		if p.Entry(c.k) != b.Entry(c.k) {
			t.Errorf("kind %d: entry differs from the bundle's", c.k)
		}
	}
	for role, want := range map[zmux.Role]struct {
		cover    *shaping.Account
		floorOut uint64
	}{
		zmux.RoleClient: {cover: &shaping.Account{Ceiling: 2000, Initial: 1000, PerMB: 100000}},
		zmux.RoleServer: {floorOut: 540},
	} {
		draw := p.Policy(role).DirectionBudget(role)
		if draw == nil {
			t.Fatalf("role %v has no budget", role)
		}
		got := draw()
		cover, ok := got.Accounts["cover"]
		if want.cover == nil && ok || want.cover != nil && (!ok || cover != *want.cover) {
			t.Errorf("role %v cover account = %+v (present %v), want %+v", role, cover, ok, want.cover)
		}
		if ongoing := got.Accounts["ongoing"]; ongoing.Kind != shaping.KindWindow || ongoing.FloorBytes != want.floorOut {
			t.Errorf("role %v ongoing account = %+v, want floor %d", role, ongoing, want.floorOut)
		}
	}
	pp := p.ConnectionPolicy(zmux.CarrierWebSocket)
	if pp == nil {
		t.Fatal("no policy")
	}
	var d carrier.ConnectionDecision
	if err := pp.Decide(&carrier.ConnectionView{}, &d); err != nil {
		t.Fatal(err)
	}
	if d.Count != 2 {
		t.Errorf("count %d", d.Count)
	}
	if pp := p.ConnectionPolicy(zmux.CarrierQUIC); pp != nil {
		t.Errorf("quic pool %v", pp)
	}
	if p.Factory()(zmux.ShapedPipe{Carrier: zmux.CarrierSplit}) != nil {
		t.Error("Factory")
	}
	if p.Policy(zmux.RoleAuto) != nil || p.Policy(0) != nil {
		t.Error("policy requires a resolved role")
	}
	// A raw carrier has no entry of its own: it takes the default one.
	if p.Shaper(zmux.ShapedPipe{Carrier: zmux.CarrierKind(8)}) == nil {
		t.Error("a raw carrier is not shaped by the default entry")
	}
}

func TestProfileHandshake(t *testing.T) {
	plan := func(n string) string {
		return `[{"handshakes":{"establish":{"hello":{"pad":` + n + `}}}}]`
	}
	p, err := NewProfile(ProfileOptions{}, mustParse(t, `{"kinds":{"default":`+plan("5")+`,"websocket":`+plan("7")+`}}`))
	if err != nil {
		t.Fatal(err)
	}
	pol := p.Policy(zmux.RoleServer)
	if pol == nil {
		t.Fatal("nil policy for server role")
	}
	h := pol.Handshake
	for kind, want := range map[string]int{"websocket": 7, "quic": 5, "": 5} {
		var u shaping.UnitPlan
		h(&shaping.HandshakeView{Kind: kind, Handshake: "establish", Message: "hello"}, &u)
		if u.Pad != want {
			t.Errorf("kind %q: pad %d, want %d", kind, u.Pad, want)
		}
	}
}

func TestProfileOrder(t *testing.T) {
	local := mustParse(t, `{"session_budget":{"down":`+coverBudget(1)+`},"kinds":{"default":[{}]}}`)
	remote := mustParse(t, bundleJSON(""))
	byLayer, _ := NewProfile(ProfileOptions{Order: ByLayer}, nil, local, remote)
	byKind, _ := NewProfile(ProfileOptions{Order: ByKind}, local, remote)
	ld, _ := local.Default()
	if byLayer.Entry(zmux.CarrierWebSocket) != ld || byLayer.Entry(0) != ld {
		t.Error("ByLayer: the first layer's default wins")
	}
	if byKind.Entry(zmux.CarrierWebSocket) != remote.Entry(zmux.CarrierWebSocket) || byKind.Entry(zmux.CarrierHTTP3) != ld {
		t.Error("ByKind: a listed kind wins over a default")
	}
	for _, p := range []*Profile{byLayer, byKind} {
		for role, want := range map[zmux.Role]uint64{zmux.RoleClient: 2000, zmux.RoleServer: 1} {
			draw := p.Policy(role).DirectionBudget(role)
			if draw == nil {
				t.Fatalf("role %v has no budget", role)
			}
			if got, ok := draw().Accounts["cover"]; !ok || got.Ceiling != want {
				t.Errorf("role %v cover account = %+v, want ceiling %d", role, got, want)
			}
		}
	}
	empty, _ := NewProfile(ProfileOptions{})
	if empty.Shaper(zmux.ShapedPipe{}) != nil || empty.Entry(zmux.CarrierQUIC) != nil {
		t.Error("empty profile")
	}
	if empty.Policy(zmux.RoleClient).DirectionBudget(zmux.RoleClient) != nil || empty.Policy(zmux.RoleServer).DirectionBudget(zmux.RoleServer) != nil {
		t.Error("empty profile has a budget")
	}
}

func TestProfileDirectionBudget(t *testing.T) {
	p, err := NewProfile(ProfileOptions{}, mustParse(t, `{"session_budget":{"down":`+noInjection+`},"kinds":{"default":[{}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	up := p.Policy(zmux.RoleClient)
	down := p.Policy(zmux.RoleServer)
	if up == nil || down == nil {
		t.Fatal("nil policy for a valid role")
	}
	if up.DirectionBudget(zmux.RoleClient) != nil {
		t.Error("missing up budget took the down budget")
	}
	if draw := down.DirectionBudget(zmux.RoleServer); draw == nil || !draw().NoInjection {
		t.Error("missing down budget")
	}
	// Budget stays nil so it never overrides zmux-go's per-role selection.
	if down.Budget != nil {
		t.Error("Policy set Budget; it must leave the per-role DirectionBudget in charge")
	}
}

// TestProfilePolicyDirectionByRole checks a client installs the up budget and a
// server the down budget from the same profile, via DirectionBudget.
func TestProfilePolicyDirectionByRole(t *testing.T) {
	p, err := NewProfile(ProfileOptions{}, mustParse(t,
		`{"session_budget":{"up":`+coverBudget(11)+`,"down":`+coverBudget(22)+`},"kinds":{"default":[{}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	for role, want := range map[zmux.Role]uint64{zmux.RoleClient: 11, zmux.RoleServer: 22} {
		pol := p.Policy(role)
		if pol == nil {
			t.Fatalf("role %v: nil policy", role)
		}
		if pol.Budget != nil {
			t.Fatalf("role %v: Policy set Budget", role)
		}
		draw := pol.DirectionBudget(role)
		if draw == nil {
			t.Fatalf("role %v: no direction budget", role)
		}
		if got, ok := draw().Accounts["cover"]; !ok || got.Ceiling != want {
			t.Errorf("role %v cover account = %+v, want ceiling %d", role, got, want)
		}
	}
}

func TestProfileRateCertificate(t *testing.T) {
	const rate = `{"machines":[{"start":0,"states":[{"enter":[{"op":"rate","rate":4080000,"burst":64}]}]}]}`
	b := mustParse(t, `{"kinds":{"default":[{}],"quic":[`+rate+`]}}`)
	p, err := NewProfile(ProfileOptions{}, b)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []zmux.Role{zmux.RoleClient, zmux.RoleServer} {
		draw := p.Policy(role).DirectionBudget(role)
		if draw == nil {
			t.Fatalf("missing rate certificate for role %v", role)
		}
		if got := draw(); got.MinGateRate != 4080000 || got.RequiredGateWait != 2*time.Millisecond {
			t.Errorf("role %v certificate = %+v", role, got)
		}
	}
	// A higher layer supplies the up budget. Only ByKind imports the QUIC
	// machine from the lower layer, which the higher budget does not certify.
	local := mustParse(t, `{"session_budget":{"up":`+noInjection+`},"kinds":{"default":[{}]}}`)
	if _, err := NewProfile(ProfileOptions{Order: ByKind}, local, b); err == nil {
		t.Fatal("accepted an up budget without the selected QUIC rate certificate")
	}
	if _, err := NewProfile(ProfileOptions{Order: ByLayer}, local, b); err != nil {
		t.Fatalf("unused QUIC entry: %v", err)
	}
	covered := mustParse(t, `{"kinds":{"default":[`+rate+`]}}`)
	if _, err := NewProfile(ProfileOptions{Order: ByKind}, covered, b); err != nil {
		t.Fatalf("budget covers the selected QUIC rate: %v", err)
	}
}

func TestSwitch(t *testing.T) {
	var s Switch
	f := s.Factory()
	pp := s.ConnectionPolicy(zmux.CarrierWebSocket)
	decide := func() int {
		var d carrier.ConnectionDecision
		if err := pp.Decide(&carrier.ConnectionView{}, &d); err != nil {
			t.Fatal(err)
		}
		return d.Count
	}
	if f(zmux.ShapedPipe{Carrier: zmux.CarrierQUIC}) != nil || decide() != 0 {
		t.Error("no profile")
	}
	p, _ := NewProfile(ProfileOptions{}, mustParse(t, bundleJSON("")))
	s.Store(p)
	if f(zmux.ShapedPipe{Carrier: zmux.CarrierQUIC}) == nil || decide() != 2 {
		t.Error("profile")
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 200 {
				f(zmux.ShapedPipe{Carrier: zmux.CarrierWebSocket})
				decide()
			}
		})
	}
	for range 50 {
		s.Store(nil)
		s.Store(p)
	}
	wg.Wait()
	s.Store(nil)
	if decide() != 0 || s.Load() != nil {
		t.Error("cleared")
	}
}
