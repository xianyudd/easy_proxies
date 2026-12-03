package pool

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"easy_proxies/internal/config"
	"easy_proxies/internal/monitor"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	singlog "github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

const (
	// Type is the outbound type name exposed to sing-box.
	Type = "pool"
	// Tag is the default outbound tag used by builder.
	Tag = "proxy-pool"

	modeSequential = "sequential"
	modeRandom     = "random"
	modeBalance    = "balance"
	// modeLatency ranks eligible members by smoothed probe latency, with stickiness.
	modeLatency = "latency"

	// unknownLatencyMs deprioritizes members that have never been successfully probed.
	// Large enough to lose to any realistic probe RTT, small enough to avoid overflow.
	unknownLatencyMs int64 = 60_000

	// activeConnLatencyPenaltyMs is added per concurrent connection in balance mode so
	// a slightly slower idle node can beat an overloaded fast node.
	activeConnLatencyPenaltyMs int64 = 100

	// stickyLatencyMarginMs: keep the previously chosen member while its score is
	// within this margin of the best candidate (reduces thrashing under noisy probes).
	stickyLatencyMarginMs int64 = 150
)

// Options controls pool outbound behaviour.
type Options struct {
	Mode              string
	Members           []string
	FailureThreshold  int
	BlacklistDuration time.Duration
	Metadata          map[string]MemberMeta
}

// MemberMeta carries optional descriptive information for monitoring UI.
type MemberMeta struct {
	Name             string
	URI              string
	Mode             string
	ListenAddress    string
	Port             uint16
	Region           string // GeoIP region code: "jp", "kr", "us", "hk", "tw", "other"
	Country          string // Full country name from GeoIP
	Source           string // Runtime config source: inline, nodes_file, subscription, free_proxy
	SubscriptionName string
	LocalSources     []config.LocalSourceRef
	Protocol         string // URI scheme
	ViaUpstream      bool   // dials through upstream_proxy detour
}

// Register wires the pool outbound into the registry.
func Register(registry *outbound.Registry) {
	outbound.Register[Options](registry, Type, newPool)
}

type memberState struct {
	outbound adapter.Outbound
	tag      string
	entry    *monitor.EntryHandle
	shared   *sharedMemberState
}

type poolOutbound struct {
	outbound.Adapter
	ctx            context.Context
	logger         singlog.ContextLogger
	manager        adapter.OutboundManager
	options        Options
	mode           string
	members        []*memberState
	mu             sync.Mutex
	rrCounter      atomic.Uint32
	monitor        *monitor.Manager
	candidatesPool sync.Pool
	// stickyTag is the last selected member for latency/balance modes.
	// Sticky selection avoids thrashing when probe noise is within stickyLatencyMarginMs.
	stickyTag string
}

func newPool(ctx context.Context, _ adapter.Router, logger singlog.ContextLogger, tag string, options Options) (adapter.Outbound, error) {
	if len(options.Members) == 0 {
		return nil, E.New("pool requires at least one member")
	}
	manager := service.FromContext[adapter.OutboundManager](ctx)
	if manager == nil {
		return nil, E.New("missing outbound manager in context")
	}
	monitorMgr := monitor.FromContext(ctx)
	normalized := normalizeOptions(options)
	memberCount := len(normalized.Members)
	p := &poolOutbound{
		Adapter: outbound.NewAdapter(Type, tag, []string{N.NetworkTCP, N.NetworkUDP}, normalized.Members),
		ctx:     ctx,
		logger:  logger,
		manager: manager,
		options: normalized,
		mode:    normalized.Mode,
		monitor: monitorMgr,
		candidatesPool: sync.Pool{
			New: func() any {
				return make([]*memberState, 0, memberCount)
			},
		},
	}

	// Register nodes immediately if monitor is available
	if monitorMgr != nil {
		if len(normalized.Members) > 1 {
			logger.Info("registering ", len(normalized.Members), " nodes to monitor")
		}
		registeredCount := 0
		for _, memberTag := range normalized.Members {
			// Acquire shared state for this tag (creates if not exists)
			state := acquireSharedState(memberTag)

			meta := normalized.Metadata[memberTag]
			info := monitor.NodeInfo{
				Tag:              memberTag,
				Name:             meta.Name,
				URI:              meta.URI,
				Mode:             meta.Mode,
				ListenAddress:    meta.ListenAddress,
				Port:             meta.Port,
				Region:           meta.Region,
				Country:          meta.Country,
				Source:           meta.Source,
				SubscriptionName: meta.SubscriptionName,
				LocalSources:     append([]config.LocalSourceRef(nil), meta.LocalSources...),
				Protocol:         meta.Protocol,
				ViaUpstream:      meta.ViaUpstream,
			}
			entry := monitorMgr.Register(info)
			if entry != nil {
				// Attach entry to shared state so all pool instances share it
				state.attachEntry(entry)
				registeredCount++
				// Set probe, release, and blacklist functions immediately
				entry.SetRelease(p.makeReleaseByTagFunc(memberTag))
				entry.SetBlacklistFn(p.makeBlacklistByTagFunc(memberTag))
				if probeFn := p.makeProbeByTagFunc(memberTag); probeFn != nil {
					entry.SetProbe(probeFn)
				}
			} else {
				logger.Warn("failed to register node: ", memberTag)
			}
		}
		if len(normalized.Members) > 1 {
			logger.Info("registered ", registeredCount, " nodes to monitor")
		}
	} else {
		logger.Warn("monitor manager is nil, skipping node registration")
	}

	// Register this pool outbound in the dialer registry for GeoIP router
	registerDialer(tag, p)

	return p, nil
}

func normalizeOptions(options Options) Options {
	if options.FailureThreshold <= 0 {
		options.FailureThreshold = 3
	}
	if options.BlacklistDuration <= 0 {
		options.BlacklistDuration = 24 * time.Hour
	}
	if options.Metadata == nil {
		options.Metadata = make(map[string]MemberMeta)
	}
	switch strings.ToLower(strings.TrimSpace(options.Mode)) {
	case modeRandom:
		options.Mode = modeRandom
	case modeBalance:
		options.Mode = modeBalance
	case modeLatency:
		options.Mode = modeLatency
	default:
		options.Mode = modeSequential
	}
	return options
}

func (p *poolOutbound) Start(stage adapter.StartStage) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	p.mu.Lock()
	err := p.initializeMembersLocked()
	p.mu.Unlock()
	if err != nil {
		return err
	}
	// 在初始化完成后，立即在后台触发健康检查
	if p.monitor != nil {
		go p.probeAllMembersOnStartup()
	}
	return nil
}

// initializeMembersLocked must be called with p.mu held
func (p *poolOutbound) initializeMembersLocked() error {
	if len(p.members) > 0 {
		return nil // Already initialized
	}

	members := make([]*memberState, 0, len(p.options.Members))
	for _, tag := range p.options.Members {
		detour, loaded := p.manager.Outbound(tag)
		if !loaded {
			return E.New("pool member not found: ", tag)
		}

		// Acquire shared state (creates if not exists, reuses if already created)
		state := acquireSharedState(tag)

		member := &memberState{
			outbound: detour,
			tag:      tag,
			shared:   state,
			entry:    state.entryHandle(),
		}

		// Connect to existing monitor entry if available
		if p.monitor != nil {
			meta := p.options.Metadata[tag]
			info := monitor.NodeInfo{
				Tag:              tag,
				Name:             meta.Name,
				URI:              meta.URI,
				Mode:             meta.Mode,
				ListenAddress:    meta.ListenAddress,
				Port:             meta.Port,
				Region:           meta.Region,
				Country:          meta.Country,
				Source:           meta.Source,
				SubscriptionName: meta.SubscriptionName,
				LocalSources:     append([]config.LocalSourceRef(nil), meta.LocalSources...),
				Protocol:         meta.Protocol,
				ViaUpstream:      meta.ViaUpstream,
			}
			entry := p.monitor.Register(info)
			if entry != nil {
				state.attachEntry(entry)
				member.entry = entry
				entry.SetRelease(p.makeReleaseFunc(member))
				entry.SetBlacklistFn(p.makeBlacklistByTagFunc(member.tag))
				if probe := p.makeProbeFunc(member); probe != nil {
					entry.SetProbe(probe)
				}
			}
		}
		members = append(members, member)
	}
	p.members = members
	p.logger.Info("pool initialized with ", len(members), " members")

	return nil
}

// probeAllMembersOnStartup performs initial health checks on all members
func (p *poolOutbound) probeAllMembersOnStartup() {
	if p.ctx.Err() != nil {
		return
	}
	destination, ok := p.monitor.DestinationForProbe()
	if !ok {
		p.logger.Warn("probe target not configured, skipping initial health check")
		// 没有配置探测目标时，标记所有节点为可用
		p.mu.Lock()
		for _, member := range p.members {
			if member.entry != nil {
				member.entry.MarkInitialCheckDone(true)
			}
		}
		p.mu.Unlock()
		return
	}

	p.logger.Info("starting initial health check for all nodes")

	p.mu.Lock()
	members := make([]*memberState, len(p.members))
	copy(members, p.members)
	p.mu.Unlock()

	// Concurrent probing with bounded workers
	const maxWorkers = 20
	type probeResult struct {
		member  *memberState
		success bool
		latency time.Duration
		err     error
	}

	results := make(chan probeResult, len(members))
	sem := make(chan struct{}, maxWorkers)

	for _, member := range members {
		select {
		case <-p.ctx.Done():
			return
		case sem <- struct{}{}:
		}
		go func(m *memberState) {
			defer func() { <-sem }() // release worker slot

			ctx, cancel := context.WithTimeout(p.ctx, 15*time.Second)
			defer cancel()

			start := time.Now()
			conn, err := m.outbound.DialContext(ctx, N.NetworkTCP, destination)
			if err != nil {
				results <- probeResult{member: m, err: fmt.Errorf("%s: %w", monitor.ProbeStageDial, err)}
				return
			}

			_, err = httpProbe(conn, destination.AddrString())
			conn.Close()
			if err != nil {
				results <- probeResult{member: m, err: fmt.Errorf("%s: %w", monitor.ProbeStageHTTP, err)}
				return
			}

			results <- probeResult{member: m, success: true, latency: time.Since(start)}
		}(member)
	}

	// Collect results
	availableCount := 0
	failedCount := 0
	stageDial, stageHTTP := 0, 0
	for range members {
		var res probeResult
		select {
		case <-p.ctx.Done():
			return
		case res = <-results:
		}
		// The result and cancellation may both be ready after a reload.
		if p.ctx.Err() != nil {
			return
		}
		if res.err != nil {
			p.logger.Warn("initial probe failed for ", res.member.tag, ": ", res.err)
			failedCount++
			errStr := res.err.Error()
			if strings.HasPrefix(errStr, monitor.ProbeStageDial) {
				stageDial++
			} else if strings.HasPrefix(errStr, monitor.ProbeStageHTTP) {
				stageHTTP++
			}
			// Prefer shared.recordFailure when available (also updates entry once).
			if res.member.shared != nil {
				res.member.shared.recordFailure(res.err, 1, p.options.BlacklistDuration)
			} else if res.member.entry != nil {
				stage := ""
				if strings.HasPrefix(errStr, monitor.ProbeStageDial) {
					stage = monitor.ProbeStageDial
				} else if strings.HasPrefix(errStr, monitor.ProbeStageHTTP) {
					stage = monitor.ProbeStageHTTP
				}
				if stage != "" {
					res.member.entry.RecordFailureStage(res.err, stage)
				} else {
					res.member.entry.RecordFailure(res.err)
				}
			}
			if res.member.entry != nil {
				res.member.entry.MarkInitialCheckDone(false)
			}
		} else {
			latencyMs := res.latency.Milliseconds()
			p.logger.Info("initial probe success for ", res.member.tag, ", latency: ", latencyMs, "ms")
			availableCount++
			if res.member.entry != nil {
				res.member.entry.RecordSuccessWithLatency(res.latency)
				res.member.entry.MarkInitialCheckDone(true)
			}
		}
	}

	p.logger.Info("initial health check completed: ", availableCount, " available, ", failedCount, " failed",
		" (dial_fail=", stageDial, " http_fail=", stageHTTP, ")")
}

func (p *poolOutbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	member, err := p.pickMember(network)
	if err != nil {
		return nil, err
	}
	p.incActive(member)
	conn, err := member.outbound.DialContext(ctx, network, destination)
	if err != nil {
		p.decActive(member)
		p.recordFailure(member, err)
		return nil, err
	}
	p.recordSuccess(member)
	return p.wrapConn(conn, member), nil
}

func (p *poolOutbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	member, err := p.pickMember(N.NetworkUDP)
	if err != nil {
		return nil, err
	}
	p.incActive(member)
	conn, err := member.outbound.ListenPacket(ctx, destination)
	if err != nil {
		p.decActive(member)
		p.recordFailure(member, err)
		return nil, err
	}
	p.recordSuccess(member)
	return p.wrapPacketConn(conn, member), nil
}

func (p *poolOutbound) pickMember(network string) (*memberState, error) {
	now := time.Now()
	candidates := p.getCandidateBuffer()
	fallbackCandidates := p.getCandidateBuffer()

	p.mu.Lock()
	if len(p.members) == 0 {
		if err := p.initializeMembersLocked(); err != nil {
			p.mu.Unlock()
			p.putCandidateBuffer(candidates)
			p.putCandidateBuffer(fallbackCandidates)
			return nil, err
		}
	}
	candidates, fallbackCandidates = p.availableMembersLocked(now, network, candidates, fallbackCandidates)
	p.mu.Unlock()

	if len(candidates) == 0 {
		p.mu.Lock()
		if p.releaseIfAllBlacklistedLocked(now) {
			candidates, fallbackCandidates = p.availableMembersLocked(now, network, candidates, fallbackCandidates)
		}
		p.mu.Unlock()
	}

	if len(candidates) == 0 && len(fallbackCandidates) > 0 {
		p.logger.Warn("no health-checked proxy available, falling back to checked-unavailable candidates")
		candidates = fallbackCandidates
		fallbackCandidates = nil
	}

	if len(candidates) == 0 {
		p.putCandidateBuffer(candidates)
		p.putCandidateBuffer(fallbackCandidates)
		return nil, E.New("no healthy proxy available")
	}

	member := p.selectMember(candidates)
	p.putCandidateBuffer(candidates)
	p.putCandidateBuffer(fallbackCandidates)
	return member, nil
}

func (p *poolOutbound) availableMembersLocked(now time.Time, network string, buf []*memberState, fallbackBuf []*memberState) ([]*memberState, []*memberState) {
	result := buf[:0]
	fallback := fallbackBuf[:0]
	for _, member := range p.members {
		// Check blacklist via shared state (auto-clears if expired)
		if member.shared != nil && member.shared.isBlacklisted(now) {
			continue
		}
		// Structural quarantine: never select (not even as fallback).
		if member.entry != nil {
			snap := member.entry.Snapshot()
			if snap.QuarantineReason != "" {
				continue
			}
		}
		if network != "" && !common.Contains(member.outbound.Network(), network) {
			continue
		}
		if member.isCheckedUnavailable() {
			fallback = append(fallback, member)
			continue
		}
		result = append(result, member)
	}
	return result, fallback
}

func (m *memberState) isCheckedUnavailable() bool {
	if m.entry == nil {
		return false
	}
	snapshot := m.entry.Snapshot()
	return snapshot.InitialCheckDone && !snapshot.Available
}

func (p *poolOutbound) releaseIfAllBlacklistedLocked(now time.Time) bool {
	if len(p.members) == 0 {
		return false
	}
	// Check if all members are blacklisted
	for _, member := range p.members {
		if member.shared == nil || !member.shared.isBlacklisted(now) {
			return false
		}
	}
	// All blacklisted, force release all
	for _, member := range p.members {
		if member.shared != nil {
			member.shared.forceRelease()
		}
	}
	p.logger.Warn("all upstream proxies were blacklisted, releasing them for retry")
	return true
}

func (p *poolOutbound) selectMember(candidates []*memberState) *memberState {
	if len(candidates) == 0 {
		return nil
	}
	if len(candidates) == 1 {
		if p != nil {
			p.stickyTag = candidates[0].tag
		}
		return candidates[0]
	}
	switch p.mode {
	case modeRandom:
		return candidates[rand.IntN(len(candidates))]
	case modeLatency:
		// Lowest EWMA latency wins; stick to previous member within a margin.
		return p.selectByScore(candidates, false)
	case modeBalance:
		// Latency-aware least-connections: score = ewma_ms + active*penalty.
		// Keeps load spreading while steering traffic toward faster nodes.
		return p.selectByScore(candidates, true)
	default:
		idx := int(p.rrCounter.Add(1)-1) % len(candidates)
		return candidates[idx]
	}
}

// memberLatencyMs returns a smoothed probe latency for ranking.
// Uses shared EWMA so single noisy probes do not flip routing every tick.
// Untested / unknown members get unknownLatencyMs so probed fast nodes win after health checks.
func memberLatencyMs(member *memberState) int64 {
	if member == nil {
		return unknownLatencyMs
	}
	var sample int64
	if member.entry != nil {
		if snap := member.entry.Snapshot(); snap.LastLatencyMs > 0 {
			sample = snap.LastLatencyMs
		}
	}
	if member.shared != nil {
		return member.shared.latencyScore(sample)
	}
	if sample > 0 {
		return sample
	}
	return unknownLatencyMs
}

func memberActive(member *memberState) int32 {
	if member == nil || member.shared == nil {
		return 0
	}
	return member.shared.activeCount()
}

// selectByScore picks the member with the lowest selection score.
// When withActivePenalty is true (balance mode), each concurrent connection adds
// activeConnLatencyPenaltyMs so overloaded fast nodes yield to idle slightly-slower ones.
// Within stickyLatencyMarginMs of the best score, the previous stickyTag is kept.
func (p *poolOutbound) selectByScore(candidates []*memberState, withActivePenalty bool) *memberState {
	var best *memberState
	var bestScore int64
	var sticky *memberState
	var stickyScore int64
	for _, member := range candidates {
		lat := memberLatencyMs(member)
		active := memberActive(member)
		score := lat
		if withActivePenalty {
			score += int64(active) * activeConnLatencyPenaltyMs
		}
		if best == nil || score < bestScore || (score == bestScore && active < memberActive(best)) {
			best = member
			bestScore = score
		}
		if p != nil && p.stickyTag != "" && member.tag == p.stickyTag {
			sticky = member
			stickyScore = score
		}
	}
	selected := best
	if sticky != nil && best != nil && sticky.tag != best.tag {
		// Keep sticky while it is still "close enough" to the best score.
		if stickyScore <= bestScore+stickyLatencyMarginMs {
			selected = sticky
		}
	}
	if p != nil && selected != nil {
		p.stickyTag = selected.tag
	}
	return selected
}

func (p *poolOutbound) recordFailure(member *memberState, cause error) {
	if member.shared == nil {
		p.logger.Warn("proxy ", member.tag, " failure (no shared state): ", cause)
		return
	}
	failures, blacklisted, _ := member.shared.recordFailure(cause, p.options.FailureThreshold, p.options.BlacklistDuration)
	if blacklisted {
		p.logger.Warn("proxy ", member.tag, " blacklisted for ", p.options.BlacklistDuration, ": ", cause)
		log.Printf("[pool] %s blacklisted for %s: %v", member.tag, p.options.BlacklistDuration, cause)
	} else {
		p.logger.Warn("proxy ", member.tag, " failure ", failures, "/", p.options.FailureThreshold, ": ", cause)
		log.Printf("[pool] %s failure %d/%d: %v", member.tag, failures, p.options.FailureThreshold, cause)
	}
}

func (p *poolOutbound) recordSuccess(member *memberState) {
	if member.shared != nil {
		member.shared.recordSuccess()
	}
}

func (p *poolOutbound) wrapConn(conn net.Conn, member *memberState) net.Conn {
	return &trackedConn{Conn: conn, release: func() {
		p.decActive(member)
	}}
}

func (p *poolOutbound) wrapPacketConn(conn net.PacketConn, member *memberState) net.PacketConn {
	return &trackedPacketConn{PacketConn: conn, release: func() {
		p.decActive(member)
	}}
}

func (p *poolOutbound) makeReleaseFunc(member *memberState) func() {
	return func() {
		if member.shared != nil {
			member.shared.forceRelease()
		}
	}
}

// httpProbe performs an HTTP probe through the connection and measures TTFB.
// It sends a minimal HTTP request and waits for the first byte of response.
func httpProbe(conn net.Conn, host string) (time.Duration, error) {
	// Build HTTP request
	req := fmt.Sprintf("GET /generate_204 HTTP/1.1\r\nHost: %s\r\nConnection: close\r\nUser-Agent: Mozilla/5.0\r\n\r\n", host)

	// Try to set write deadline (ignore errors for connections that don't support it)
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))

	// Record time just before sending request
	start := time.Now()

	// Send HTTP request
	if _, err := conn.Write([]byte(req)); err != nil {
		return 0, fmt.Errorf("write request: %w", err)
	}

	// Try to set read deadline (ignore errors for connections that don't support it)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))

	// Read first byte (TTFB - Time To First Byte)
	reader := bufio.NewReader(conn)
	_, err := reader.ReadByte()
	if err != nil {
		return 0, fmt.Errorf("read response: %w", err)
	}

	// Calculate TTFB
	ttfb := time.Since(start)
	return ttfb, nil
}

func (p *poolOutbound) makeProbeFunc(member *memberState) func(ctx context.Context) (time.Duration, error) {
	if p.monitor == nil {
		return nil
	}
	destination, ok := p.monitor.DestinationForProbe()
	if !ok {
		return nil
	}
	return func(ctx context.Context) (time.Duration, error) {
		start := time.Now()
		conn, err := member.outbound.DialContext(ctx, N.NetworkTCP, destination)
		if err != nil {
			if member.entry != nil {
				member.entry.RecordFailureStage(err, monitor.ProbeStageDial)
			}
			return 0, fmt.Errorf("%s: %w", monitor.ProbeStageDial, err)
		}
		defer conn.Close()
		dialDur := time.Since(start)

		// Perform HTTP probe to measure actual latency (TTFB)
		httpDur, err := httpProbe(conn, destination.AddrString())
		if err != nil {
			if member.entry != nil {
				member.entry.RecordFailureStage(err, monitor.ProbeStageHTTP)
			}
			return 0, fmt.Errorf("%s: %w", monitor.ProbeStageHTTP, err)
		}

		// Total duration = dial time + HTTP probe
		duration := time.Since(start)
		if member.entry != nil {
			member.entry.RecordSuccessWithLatencyBreakdown(duration, dialDur, httpDur)
		}
		// Clear pool blacklist on successful probe — a node that passes
		// health check should be available for selection immediately,
		// not remain blacklisted for the full duration (fixes #8, #9).
		if member.shared != nil {
			member.shared.forceRelease()
		}
		return duration, nil
	}
}

// makeProbeByTagFunc creates a probe function that works before member initialization
func (p *poolOutbound) makeProbeByTagFunc(tag string) func(ctx context.Context) (time.Duration, error) {
	if p.monitor == nil {
		return nil
	}
	destination, ok := p.monitor.DestinationForProbe()
	if !ok {
		return nil
	}
	return func(ctx context.Context) (time.Duration, error) {
		// Ensure members are initialized
		p.mu.Lock()
		if len(p.members) == 0 {
			if err := p.initializeMembersLocked(); err != nil {
				p.mu.Unlock()
				return 0, err
			}
		}

		// Find the member by tag
		var member *memberState
		for _, m := range p.members {
			if m.tag == tag {
				member = m
				break
			}
		}
		p.mu.Unlock()

		if member == nil {
			return 0, E.New("member not found: ", tag)
		}

		start := time.Now()
		conn, err := member.outbound.DialContext(ctx, N.NetworkTCP, destination)
		if err != nil {
			if member.entry != nil {
				member.entry.RecordFailureStage(err, monitor.ProbeStageDial)
			}
			return 0, fmt.Errorf("%s: %w", monitor.ProbeStageDial, err)
		}
		defer conn.Close()
		dialDur := time.Since(start)

		// Perform HTTP probe to measure actual latency (TTFB)
		httpDur, err := httpProbe(conn, destination.AddrString())
		if err != nil {
			if member.entry != nil {
				member.entry.RecordFailureStage(err, monitor.ProbeStageHTTP)
			}
			return 0, fmt.Errorf("%s: %w", monitor.ProbeStageHTTP, err)
		}

		// Total duration = dial time + TTFB
		duration := time.Since(start)
		if member.entry != nil {
			member.entry.RecordSuccessWithLatencyBreakdown(duration, dialDur, httpDur)
		}
		// Clear pool blacklist on successful probe (fixes #8, #9)
		if member.shared != nil {
			member.shared.forceRelease()
		}
		return duration, nil
	}
}

// makeReleaseByTagFunc creates a release function that works before member initialization
func (p *poolOutbound) makeReleaseByTagFunc(tag string) func() {
	return func() {
		releaseSharedMember(tag)
	}
}

// makeBlacklistByTagFunc creates a blacklist function for manual ban via API
func (p *poolOutbound) makeBlacklistByTagFunc(tag string) func(time.Duration) {
	return func(duration time.Duration) {
		blacklistSharedMember(tag, duration)
	}
}

type trackedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

type trackedPacketConn struct {
	net.PacketConn
	once    sync.Once
	release func()
}

func (c *trackedPacketConn) Close() error {
	err := c.PacketConn.Close()
	c.once.Do(c.release)
	return err
}

func (p *poolOutbound) incActive(member *memberState) {
	if member.shared != nil {
		member.shared.incActive()
	}
}

func (p *poolOutbound) decActive(member *memberState) {
	if member.shared != nil {
		member.shared.decActive()
	}
}

func (p *poolOutbound) getCandidateBuffer() []*memberState {
	if buf := p.candidatesPool.Get(); buf != nil {
		return buf.([]*memberState)
	}
	return make([]*memberState, 0, len(p.options.Members))
}

func (p *poolOutbound) putCandidateBuffer(buf []*memberState) {
	if buf == nil {
		return
	}
	const maxCached = 4096
	if cap(buf) > maxCached {
		return
	}
	p.candidatesPool.Put(buf[:0])
}
