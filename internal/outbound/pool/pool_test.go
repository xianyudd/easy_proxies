package pool

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"easy_proxies/internal/monitor"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

// Construction only needs the manager to be present in the context.
type poolConstructorTestManager struct{ adapter.OutboundManager }

func TestSelectMemberRandomConcurrent(t *testing.T) {
	const tag = "test-random-selection"
	t.Cleanup(func() { dialerRegistry.Delete(tag) })
	ctx := service.ContextWith[adapter.OutboundManager](context.Background(), poolConstructorTestManager{})
	out, err := newPool(ctx, nil, log.NewNOPFactory().Logger(), tag, Options{
		Mode: modeRandom, Members: []string{"a", "b", "c"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p := out.(*poolOutbound)
	candidates := []*memberState{{tag: "a"}, {tag: "b"}, {tag: "c"}}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				got := p.selectMember(candidates)
				if got != candidates[0] && got != candidates[1] && got != candidates[2] {
					t.Errorf("random selection returned a non-candidate: %v", got)
					return
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkNewSingleMemberPool(b *testing.B) {
	const tag = "benchmark-single-member"
	b.Cleanup(func() { dialerRegistry.Delete(tag) })
	ctx := service.ContextWith[adapter.OutboundManager](context.Background(), poolConstructorTestManager{})
	logger := log.NewNOPFactory().Logger()
	options := Options{Mode: modeSequential, Members: []string{"node"}, Metadata: map[string]MemberMeta{"node": {}}}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := newPool(ctx, nil, logger, tag, options); err != nil {
			b.Fatal(err)
		}
	}
}

type testOutbound struct {
	outbound.Adapter
}

func newTestOutbound(tag string, networks []string) *testOutbound {
	return &testOutbound{
		Adapter: outbound.NewAdapter("test", tag, networks, nil),
	}
}

func (t testOutbound) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	return nil, nil
}

func (t testOutbound) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, nil
}

type cancelProbeOutbound struct {
	*testOutbound
	started chan struct{}
}

func (o *cancelProbeOutbound) DialContext(ctx context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
	close(o.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCanceledStartupProbeKeepsNodeHealth(t *testing.T) {
	mgr, err := monitor.NewManager(monitor.Config{ProbeTarget: "http://127.0.0.1/generate_204"})
	if err != nil {
		t.Fatal(err)
	}
	entry := mgr.Register(monitor.NodeInfo{Tag: "healthy"})
	entry.MarkInitialCheckDone(true)
	out := &cancelProbeOutbound{
		testOutbound: newTestOutbound("healthy", []string{N.NetworkTCP}),
		started:      make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &poolOutbound{
		ctx: ctx, monitor: mgr, logger: log.NewNOPFactory().Logger(),
		members: []*memberState{{tag: "healthy", outbound: out, entry: entry}},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.probeAllMembersOnStartup()
	}()
	select {
	case <-out.started:
		cancel()
	case <-time.After(time.Second):
		t.Fatal("probe did not start")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("probe did not finish after instance cancellation")
	}
	if got := entry.Snapshot(); !got.Available || got.LastError != "" {
		t.Fatalf("canceled probe changed node health: %+v", got)
	}
}

func TestAvailableMembersLockedExcludesCheckedUnavailableNodes(t *testing.T) {
	mgr, err := monitor.NewManager(monitor.Config{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	available := mgr.Register(monitor.NodeInfo{Tag: "available"})
	available.MarkInitialCheckDone(true)

	unavailable := mgr.Register(monitor.NodeInfo{Tag: "unavailable"})
	unavailable.MarkInitialCheckDone(false)

	unchecked := mgr.Register(monitor.NodeInfo{Tag: "unchecked"})

	p := &poolOutbound{
		members: []*memberState{
			{tag: "available", outbound: newTestOutbound("available", []string{N.NetworkTCP}), entry: available, shared: acquireSharedState("available")},
			{tag: "unavailable", outbound: newTestOutbound("unavailable", []string{N.NetworkTCP}), entry: unavailable, shared: acquireSharedState("unavailable")},
			{tag: "unchecked", outbound: newTestOutbound("unchecked", []string{N.NetworkTCP}), entry: unchecked, shared: acquireSharedState("unchecked")},
		},
	}

	candidates, fallback := p.availableMembersLocked(time.Now(), N.NetworkTCP, nil, nil)

	if len(candidates) != 2 {
		t.Fatalf("expected 2 primary candidates, got %d", len(candidates))
	}
	for _, member := range candidates {
		if member.tag == "unavailable" {
			t.Fatalf("checked-unavailable member was included in primary candidates")
		}
	}
	if len(fallback) != 1 || fallback[0].tag != "unavailable" {
		t.Fatalf("expected unavailable fallback candidate, got %#v", fallback)
	}
}

func TestAvailableMembersLockedKeepsUnavailableNodesAsFallback(t *testing.T) {
	mgr, err := monitor.NewManager(monitor.Config{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	first := mgr.Register(monitor.NodeInfo{Tag: "first"})
	first.MarkInitialCheckDone(false)
	second := mgr.Register(monitor.NodeInfo{Tag: "second"})
	second.MarkInitialCheckDone(false)

	p := &poolOutbound{
		members: []*memberState{
			{tag: "first", outbound: newTestOutbound("first", []string{N.NetworkTCP}), entry: first, shared: acquireSharedState("first")},
			{tag: "second", outbound: newTestOutbound("second", []string{N.NetworkTCP}), entry: second, shared: acquireSharedState("second")},
		},
	}

	candidates, fallback := p.availableMembersLocked(time.Now(), N.NetworkTCP, nil, nil)

	if len(candidates) != 0 {
		t.Fatalf("expected no primary candidates, got %d", len(candidates))
	}
	if len(fallback) != 2 {
		t.Fatalf("expected 2 fallback candidates, got %d", len(fallback))
	}
}

func TestSelectMemberLatencyPrefersFasterNode(t *testing.T) {
	ResetSharedStateStore()
	mgr, err := monitor.NewManager(monitor.Config{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	fast := mgr.Register(monitor.NodeInfo{Tag: "fast"})
	fast.MarkInitialCheckDone(true)
	fast.RecordSuccessWithLatency(100 * time.Millisecond)

	slow := mgr.Register(monitor.NodeInfo{Tag: "slow"})
	slow.MarkInitialCheckDone(true)
	slow.RecordSuccessWithLatency(800 * time.Millisecond)

	fastShared := acquireSharedState("fast")
	slowShared := acquireSharedState("slow")
	fastShared.attachEntry(fast)
	slowShared.attachEntry(slow)

	p := &poolOutbound{mode: modeLatency}
	candidates := []*memberState{
		{tag: "slow", outbound: newTestOutbound("slow", []string{N.NetworkTCP}), entry: slow, shared: slowShared},
		{tag: "fast", outbound: newTestOutbound("fast", []string{N.NetworkTCP}), entry: fast, shared: fastShared},
	}
	got := p.selectMember(candidates)
	if got == nil || got.tag != "fast" {
		t.Fatalf("latency mode selected %#v, want fast", got)
	}
}

func TestSelectMemberBalancePrefersFasterWhenIdle(t *testing.T) {
	ResetSharedStateStore()
	mgr, err := monitor.NewManager(monitor.Config{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	fast := mgr.Register(monitor.NodeInfo{Tag: "fast"})
	fast.MarkInitialCheckDone(true)
	fast.RecordSuccessWithLatency(200 * time.Millisecond)

	slow := mgr.Register(monitor.NodeInfo{Tag: "slow"})
	slow.MarkInitialCheckDone(true)
	slow.RecordSuccessWithLatency(900 * time.Millisecond)

	fastShared := acquireSharedState("fast")
	slowShared := acquireSharedState("slow")
	fastShared.attachEntry(fast)
	slowShared.attachEntry(slow)

	p := &poolOutbound{mode: modeBalance}
	candidates := []*memberState{
		{tag: "slow", outbound: newTestOutbound("slow", []string{N.NetworkTCP}), entry: slow, shared: slowShared},
		{tag: "fast", outbound: newTestOutbound("fast", []string{N.NetworkTCP}), entry: fast, shared: fastShared},
	}
	got := p.selectMember(candidates)
	if got == nil || got.tag != "fast" {
		t.Fatalf("balance mode selected %#v, want fast when both idle", got)
	}
}

func TestSelectMemberBalanceActivePenaltyCanPreferIdleSlowerNode(t *testing.T) {
	ResetSharedStateStore()
	mgr, err := monitor.NewManager(monitor.Config{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// fast=200ms with 5 active → score 200+500=700
	// slow=300ms with 0 active → score 300 → slow wins
	fast := mgr.Register(monitor.NodeInfo{Tag: "fast"})
	fast.MarkInitialCheckDone(true)
	fast.RecordSuccessWithLatency(200 * time.Millisecond)

	slow := mgr.Register(monitor.NodeInfo{Tag: "slow"})
	slow.MarkInitialCheckDone(true)
	slow.RecordSuccessWithLatency(300 * time.Millisecond)

	fastShared := acquireSharedState("fast")
	slowShared := acquireSharedState("slow")
	fastShared.attachEntry(fast)
	slowShared.attachEntry(slow)
	for i := 0; i < 5; i++ {
		fastShared.incActive()
	}

	p := &poolOutbound{mode: modeBalance}
	candidates := []*memberState{
		{tag: "fast", outbound: newTestOutbound("fast", []string{N.NetworkTCP}), entry: fast, shared: fastShared},
		{tag: "slow", outbound: newTestOutbound("slow", []string{N.NetworkTCP}), entry: slow, shared: slowShared},
	}
	got := p.selectMember(candidates)
	if got == nil || got.tag != "slow" {
		t.Fatalf("balance mode selected %#v, want idle slower node under active penalty", got)
	}
}

func TestSelectMemberLatencyPrefersProbedOverUnknown(t *testing.T) {
	ResetSharedStateStore()
	mgr, err := monitor.NewManager(monitor.Config{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	probed := mgr.Register(monitor.NodeInfo{Tag: "probed"})
	probed.MarkInitialCheckDone(true)
	probed.RecordSuccessWithLatency(1500 * time.Millisecond)

	unknown := mgr.Register(monitor.NodeInfo{Tag: "unknown"})
	unknown.MarkInitialCheckDone(true) // available but no latency sample yet

	probedShared := acquireSharedState("probed")
	unknownShared := acquireSharedState("unknown")
	probedShared.attachEntry(probed)
	unknownShared.attachEntry(unknown)

	p := &poolOutbound{mode: modeLatency}
	candidates := []*memberState{
		{tag: "unknown", outbound: newTestOutbound("unknown", []string{N.NetworkTCP}), entry: unknown, shared: unknownShared},
		{tag: "probed", outbound: newTestOutbound("probed", []string{N.NetworkTCP}), entry: probed, shared: probedShared},
	}
	got := p.selectMember(candidates)
	if got == nil || got.tag != "probed" {
		t.Fatalf("latency mode selected %#v, want probed over unknown", got)
	}
}

func TestNormalizeOptionsAcceptsLatencyMode(t *testing.T) {
	got := normalizeOptions(Options{Mode: "LATENCY", Members: []string{"a"}})
	if got.Mode != modeLatency {
		t.Fatalf("mode=%q, want %q", got.Mode, modeLatency)
	}
}

func TestRecordFailureUsesCallerBlacklistDuration(t *testing.T) {
	ResetSharedStateStore()
	tag := "mp-node"
	state := acquireSharedState(tag)
	_, bl1, _ := state.recordFailure(errors.New("e1"), 2, 2*time.Second)
	if bl1 {
		t.Fatalf("should not blacklist on first failure")
	}
	_, bl2, until := state.recordFailure(errors.New("e2"), 2, 2*time.Second)
	if !bl2 {
		t.Fatalf("expected blacklist on second failure")
	}
	remain := time.Until(until)
	if remain > 5*time.Second || remain < 0 {
		t.Fatalf("expected ~2s blacklist window, remain=%v until=%v", remain, until)
	}
	if !state.isBlacklisted(time.Now()) {
		t.Fatalf("expected blacklisted now")
	}
}

func TestEffectiveMultiportDefaults(t *testing.T) {
	// This checks preservation of an explicit threshold, not the config package's defaults.
	opts := normalizeOptions(Options{Mode: "balance", FailureThreshold: 3, BlacklistDuration: 24 * time.Hour, Members: []string{"a"}})
	if opts.FailureThreshold != 3 {
		t.Fatalf("threshold=%d", opts.FailureThreshold)
	}
}

func TestLatencyScoreEWMASmoothsSpike(t *testing.T) {
	ResetSharedStateStore()
	s := acquireSharedState("n1")
	if got := s.latencyScore(100); got != 100 {
		t.Fatalf("first sample = %d, want 100", got)
	}
	// same sample should not recompute
	if got := s.latencyScore(100); got != 100 {
		t.Fatalf("same sample = %d", got)
	}
	// spike 1000 → ewma = 0.3*1000 + 0.7*100 = 370
	if got := s.latencyScore(1000); got != 370 {
		t.Fatalf("after spike = %d, want 370", got)
	}
}

func TestSelectMemberStickyWithinMargin(t *testing.T) {
	ResetSharedStateStore()
	mgr, err := monitor.NewManager(monitor.Config{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// sticky a is clearly worse (500ms); b is first-sample 50ms → outside margin, switch.
	a := mgr.Register(monitor.NodeInfo{Tag: "a"})
	a.MarkInitialCheckDone(true)
	a.RecordSuccessWithLatency(500 * time.Millisecond)

	b := mgr.Register(monitor.NodeInfo{Tag: "b"})
	b.MarkInitialCheckDone(true)
	b.RecordSuccessWithLatency(50 * time.Millisecond)

	sa := acquireSharedState("a")
	sb := acquireSharedState("b")
	sa.attachEntry(a)
	sb.attachEntry(b)

	p := &poolOutbound{mode: modeLatency, stickyTag: "a"}
	candidates := []*memberState{
		{tag: "b", outbound: newTestOutbound("b", []string{N.NetworkTCP}), entry: b, shared: sb},
		{tag: "a", outbound: newTestOutbound("a", []string{N.NetworkTCP}), entry: a, shared: sa},
	}
	got := p.selectMember(candidates)
	if got == nil || got.tag != "b" {
		t.Fatalf("selected %#v, want switch to clearly better b outside sticky margin", got)
	}
}

func TestSelectMemberStickyKeepsWhenSlightlyWorse(t *testing.T) {
	ResetSharedStateStore()
	mgr, err := monitor.NewManager(monitor.Config{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// sticky a at 200; best b at 120 (delta 80 < 150) → keep a
	a := mgr.Register(monitor.NodeInfo{Tag: "a"})
	a.MarkInitialCheckDone(true)
	a.RecordSuccessWithLatency(200 * time.Millisecond)

	b := mgr.Register(monitor.NodeInfo{Tag: "b"})
	b.MarkInitialCheckDone(true)
	b.RecordSuccessWithLatency(120 * time.Millisecond)

	sa := acquireSharedState("a")
	sb := acquireSharedState("b")
	sa.attachEntry(a)
	sb.attachEntry(b)

	p := &poolOutbound{mode: modeLatency, stickyTag: "a"}
	candidates := []*memberState{
		{tag: "b", outbound: newTestOutbound("b", []string{N.NetworkTCP}), entry: b, shared: sb},
		{tag: "a", outbound: newTestOutbound("a", []string{N.NetworkTCP}), entry: a, shared: sa},
	}
	got := p.selectMember(candidates)
	if got == nil || got.tag != "a" {
		t.Fatalf("selected %#v, want sticky a within margin", got)
	}
}
