package builder

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"easy_proxies/internal/config"
	"easy_proxies/internal/geoip"
	poolout "easy_proxies/internal/outbound/pool"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/auth"
	"github.com/sagernet/sing/common/json/badoption"
)

// Build converts high level config into sing-box Options tree.
func Build(cfg *config.Config) (option.Options, error) {
	upstreamProxy := strings.TrimSpace(cfg.UpstreamProxy)
	const upstreamProxyTag = "__upstream_proxy"
	baseOutbounds := make([]option.Outbound, 0, len(cfg.Nodes))
	memberTags := make([]string, 0, len(cfg.Nodes))
	metadata := make(map[string]poolout.MemberMeta)
	var failedNodes []string
	usedTags := make(map[string]int) // Track tag usage for uniqueness

	// Prefetch ECH configs for all nodes up front (parallel, disk-backed).
	// buildTLSOptions then injects Config so handshakes skip live DoH.
	prefetchECHForNodes(cfg.Nodes)

	// Initialize GeoIP lookup if enabled. Free-proxy nodes usually arrive as
	// bare IP:port entries without country hints, so when a local database is
	// already present we also use it for classification even if the GeoIP HTTP
	// router itself is disabled. The optional classification path never
	// downloads a database; it must not block startup/reload on network I/O.
	var geoLookup *geoip.Lookup
	if cfg.GeoIP.Enabled && cfg.GeoIP.DatabasePath != "" {
		var err error
		// Use auto-update if enabled
		if cfg.GeoIP.AutoUpdateEnabled {
			interval := cfg.GeoIP.AutoUpdateInterval
			if interval == 0 {
				interval = 24 * time.Hour // Default to 24 hours
			}
			geoLookup, err = geoip.NewWithAutoUpdate(cfg.GeoIP.DatabasePath, interval)
		} else {
			geoLookup, err = geoip.New(cfg.GeoIP.DatabasePath)
		}
		if err != nil {
			log.Printf("⚠️  GeoIP database load failed: %v (region routing disabled)", err)
		} else {
			log.Printf("✅ GeoIP database loaded: %s", cfg.GeoIP.DatabasePath)
		}
	} else if cfg.GeoIP.DatabasePath != "" && hasNodeSource(cfg.Nodes, config.NodeSourceFreeProxy) {
		var err error
		geoLookup, err = geoip.OpenExisting(cfg.GeoIP.DatabasePath)
		if err != nil {
			log.Printf("⚠️  GeoIP database unavailable for free-proxy classification: %v (free-proxy region fallback uses labels/manual overrides)", err)
		} else {
			log.Printf("✅ GeoIP database loaded for free-proxy classification: %s", cfg.GeoIP.DatabasePath)
		}
	}

	// Track nodes by region for GeoIP routing
	regionMembers := make(map[string][]string)
	for _, region := range geoip.AllRegions() {
		regionMembers[region] = []string{}
	}

	totalNodes := len(cfg.Nodes)
	for i, node := range cfg.Nodes {
		// 进度行属于每次构建必然输出、信息密度低的日志，仅在 debug/trace 级别打印
		if debugLogLevel(cfg.LogLevel) && i > 0 && i%1000 == 0 {
			log.Printf("⏳ Building nodes... %d/%d", i, totalNodes)
		}
		baseTag := sanitizeTag(node.Name)
		if baseTag == "" {
			baseTag = fmt.Sprintf("node-%d", len(memberTags)+1)
		}

		// Ensure tag uniqueness by appending a counter if needed
		tag := baseTag
		if count, exists := usedTags[baseTag]; exists {
			usedTags[baseTag] = count + 1
			tag = fmt.Sprintf("%s-%d", baseTag, count+1)
		} else {
			usedTags[baseTag] = 1
		}

		outbound, err := buildNodeOutbound(tag, node.URI, cfg.SkipCertVerify)
		if err != nil {
			if node.Source == config.NodeSourceLocal || len(node.LocalSources) > 0 {
				return option.Options{}, fmt.Errorf("local source member %d cannot be built; configuration rejected", i+1)
			}
			log.Printf("❌ Failed to build node '%s': %v (skipping)", node.Name, err)
			failedNodes = append(failedNodes, node.Name)
			continue
		}
		viaUpstream := false
		if upstreamProxy != "" && !shouldBypassUpstreamProxy(node.URI, cfg.UpstreamProxyBypass) {
			applyOutboundDetour(&outbound, upstreamProxyTag)
			viaUpstream = true
		}
		memberTags = append(memberTags, tag)
		baseOutbounds = append(baseOutbounds, outbound)
		meta := poolout.MemberMeta{
			Name:             node.Name,
			URI:              node.URI,
			Mode:             cfg.Mode,
			Source:           string(node.Source),
			SubscriptionName: node.SubscriptionName,
			LocalSources:     append([]config.LocalSourceRef(nil), node.LocalSources...),
			Protocol:         nodeScheme(node.URI),
			ViaUpstream:      viaUpstream,
		}
		// For multi-port and hybrid modes, use per-node port
		if cfg.Mode == "multi-port" || cfg.Mode == "hybrid" {
			meta.ListenAddress = cfg.MultiPort.Address
			meta.Port = node.Port
		} else {
			meta.ListenAddress = cfg.Listener.Address
			meta.Port = cfg.Listener.Port
		}

		// Default region (will be updated by concurrent GeoIP resolution)
		meta.Region = geoip.RegionOther
		meta.Country = "Unknown"

		metadata[tag] = meta
	}

	// Concurrent GeoIP resolution
	if geoLookup != nil && geoLookup.IsEnabled() {
		geoStart := time.Now()
		log.Printf("🌍 Resolving GeoIP for %d nodes (concurrent)...", len(memberTags))

		type geoResult struct {
			index  int
			tag    string
			region geoip.RegionInfo
		}

		results := make(chan geoResult, len(memberTags))
		var wg sync.WaitGroup

		// Worker pool: min(32, len(memberTags))
		workerCount := 32
		if len(memberTags) < workerCount {
			workerCount = len(memberTags)
		}

		// Job channel
		type geoJob struct {
			index int
			tag   string
			uri   string
		}
		jobs := make(chan geoJob, len(memberTags))

		// Start workers
		for w := 0; w < workerCount; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for job := range jobs {
					region := geoLookup.LookupURI(job.uri)
					results <- geoResult{index: job.index, tag: job.tag, region: region}
				}
			}()
		}

		// Send jobs — free-proxy nodes skip the GeoIP DB lookup (too many to
		// query synchronously at startup) and fall through to text-based region
		// classification below.
		for i, tag := range memberTags {
			meta := metadata[tag]
			if meta.Source == string(config.NodeSourceFreeProxy) {
				continue
			}
			jobs <- geoJob{index: i, tag: tag, uri: meta.URI}
		}
		close(jobs)

		// Wait for completion and close results
		go func() {
			wg.Wait()
			close(results)
		}()

		// Collect results
		for res := range results {
			meta := metadata[res.tag]
			overrideRegion, hasOverride := cfg.RegionOverrideForURI(meta.URI)
			resolvedRegion, resolvedCountry := resolveRegionForNode(res.region, meta.Name+"\n"+res.tag+"\n"+meta.URI, overrideRegion, hasOverride)
			meta.Region = resolvedRegion
			meta.Country = resolvedCountry
			metadata[res.tag] = meta
			regionMembers[resolvedRegion] = append(regionMembers[resolvedRegion], res.tag)
		}

		log.Printf("🌍 GeoIP resolution completed in %.1fs", time.Since(geoStart).Seconds())

		// Free-proxy nodes were skipped in GeoIP lookup; classify them by name/URI text.
		for _, tag := range memberTags {
			meta := metadata[tag]
			if meta.Source != string(config.NodeSourceFreeProxy) {
				continue
			}
			overrideRegion, hasOverride := cfg.RegionOverrideForURI(meta.URI)
			resolvedRegion, resolvedCountry := resolveRegionForNode(geoip.RegionInfo{}, meta.Name+"\n"+tag+"\n"+meta.URI, overrideRegion, hasOverride)
			meta.Region = resolvedRegion
			meta.Country = resolvedCountry
			metadata[tag] = meta
			regionMembers[resolvedRegion] = append(regionMembers[resolvedRegion], tag)
		}
	} else {
		// No GeoIP - use name/URI matching first, then fallback to "other"
		for _, tag := range memberTags {
			meta := metadata[tag]
			resolvedRegion := classifyRegionFromText(meta.Name + "\n" + tag + "\n" + meta.URI)
			if resolvedRegion == "" {
				resolvedRegion = geoip.RegionOther
			}
			if overrideRegion, ok := cfg.RegionOverrideForURI(meta.URI); ok {
				resolvedRegion = overrideRegion
			}
			meta.Region = resolvedRegion
			if overrideRegion, ok := cfg.RegionOverrideForURI(meta.URI); ok {
				meta.Country = geoip.RegionName(overrideRegion) + " (manual)"
			} else if resolvedRegion == geoip.RegionOther {
				meta.Country = "Unknown"
			} else {
				meta.Country = geoip.RegionName(resolvedRegion) + " (name matched)"
			}
			metadata[tag] = meta
			regionMembers[resolvedRegion] = append(regionMembers[resolvedRegion], tag)
		}
	}

	// Close GeoIP database after lookup
	if geoLookup != nil {
		geoLookup.Close()
	}

	// Check if we have at least one valid node
	if len(baseOutbounds) == 0 {
		return option.Options{}, fmt.Errorf("no valid nodes available (all %d nodes failed to build)", len(cfg.Nodes))
	}

	// Log summary
	if len(failedNodes) > 0 {
		log.Printf("⚠️  %d/%d nodes failed and were skipped: %v", len(failedNodes), len(cfg.Nodes), failedNodes)
	}
	log.Printf("✅ Successfully built %d/%d nodes", len(baseOutbounds), len(cfg.Nodes))

	// Log GeoIP region distribution
	if cfg.GeoIP.Enabled {
		log.Println("🌍 GeoIP Region Distribution:")
		for _, region := range geoip.AllRegions() {
			count := len(regionMembers[region])
			if count > 0 {
				log.Printf("   %s %s: %d nodes", geoip.RegionEmoji(region), geoip.RegionName(region), count)
			}
		}
	}

	// Print proxy links for each node
	printProxyLinks(cfg, metadata)

	var (
		inbounds  []option.Inbound
		outbounds = make([]option.Outbound, 0, len(baseOutbounds)+1)
		route     option.RouteOptions
	)
	if upstreamProxy != "" {
		proxyOutbound, err := buildNodeOutbound(upstreamProxyTag, upstreamProxy, cfg.SkipCertVerify)
		if err != nil {
			return option.Options{}, fmt.Errorf("build upstream_proxy: %w", err)
		}
		outbounds = append(outbounds, proxyOutbound)
		log.Printf("🔗 Upstream proxy detour enabled: %s", upstreamProxyTag)
	}
	outbounds = append(outbounds, baseOutbounds...)

	// Determine which components to enable based on mode
	enablePoolInbound := cfg.Mode == "pool" || cfg.Mode == "hybrid"
	enableMultiPort := cfg.Mode == "multi-port" || cfg.Mode == "hybrid"

	if !enablePoolInbound && !enableMultiPort {
		return option.Options{}, fmt.Errorf("unsupported mode %s", cfg.Mode)
	}

	// Build pool inbound (single entry point for all nodes)
	if enablePoolInbound {
		inbound, err := buildPoolInbound(cfg)
		if err != nil {
			return option.Options{}, err
		}
		inbounds = append(inbounds, inbound)
		poolOptions := poolout.Options{
			Mode:              cfg.Pool.Mode,
			Members:           memberTags,
			FailureThreshold:  cfg.Pool.FailureThreshold,
			BlacklistDuration: cfg.Pool.BlacklistDuration,
			Metadata:          metadata,
		}
		outbounds = append(outbounds, option.Outbound{
			Type:    poolout.Type,
			Tag:     poolout.Tag,
			Options: &poolOptions,
		})
		route.Final = poolout.Tag
	}

	// Build multi-port inbounds (one port per node, excluding free-proxy nodes)
	if enableMultiPort {
		addr, err := parseAddr(cfg.MultiPort.Address)
		if err != nil {
			return option.Options{}, fmt.Errorf("parse multi-port address: %w", err)
		}
		for _, tag := range memberTags {
			meta := metadata[tag]
			if meta.Source == string(config.NodeSourceFreeProxy) {
				continue
			}
			perMeta := map[string]poolout.MemberMeta{tag: meta}
			poolTag := fmt.Sprintf("%s-%s", poolout.Tag, tag)
			perOptions := poolout.Options{
				Mode:              "sequential",
				Members:           []string{tag},
				FailureThreshold:  cfg.Pool.EffectiveMultiportFailureThreshold(),
				BlacklistDuration: cfg.Pool.EffectiveMultiportBlacklistDuration(),
				Metadata:          perMeta,
			}
			perPool := option.Outbound{
				Type:    poolout.Type,
				Tag:     poolTag,
				Options: &perOptions,
			}
			outbounds = append(outbounds, perPool)
			inboundOptions := &option.HTTPMixedInboundOptions{
				ListenOptions: option.ListenOptions{
					Listen:     addr,
					ListenPort: meta.Port,
				},
			}
			username := cfg.MultiPort.Username
			password := cfg.MultiPort.Password
			if username != "" {
				inboundOptions.Users = []auth.User{{Username: username, Password: password}}
			}
			inboundTag := fmt.Sprintf("in-%s", tag)
			inbounds = append(inbounds, option.Inbound{
				Type:    C.TypeMixed,
				Tag:     inboundTag,
				Options: inboundOptions,
			})
			route.Rules = append(route.Rules, option.Rule{
				Type: C.RuleTypeDefault,
				DefaultOptions: option.DefaultRule{
					RawDefaultRule: option.RawDefaultRule{
						Inbound: badoption.Listable[string]{inboundTag},
					},
					RuleAction: option.RuleAction{
						Action: C.RuleActionTypeRoute,
						RouteOptions: option.RouteActionOptions{
							Outbound: poolTag,
						},
					},
				},
			})
		}
	}

	// Build region-based pool outbounds for GeoIP routing and Android
	// per-region proxy ports. Android uses the same pool-{region} dialers even
	// when the GeoIP HTTP router itself is disabled.
	if cfg.GeoIP.Enabled || cfg.AndroidProxy.Enabled {
		// Create pool outbound for each region that has nodes
		for _, region := range geoip.AllRegions() {
			members := regionMembers[region]
			if len(members) == 0 {
				continue
			}

			// Build metadata for this region's members
			regionMeta := make(map[string]poolout.MemberMeta)
			for _, tag := range members {
				regionMeta[tag] = metadata[tag]
			}

			regionPoolTag := fmt.Sprintf("pool-%s", region)
			regionPoolOptions := poolout.Options{
				Mode:              cfg.Pool.Mode,
				Members:           members,
				FailureThreshold:  cfg.Pool.FailureThreshold,
				BlacklistDuration: cfg.Pool.BlacklistDuration,
				Metadata:          regionMeta,
			}
			outbounds = append(outbounds, option.Outbound{
				Type:    poolout.Type,
				Tag:     regionPoolTag,
				Options: &regionPoolOptions,
			})
		}

		if cfg.GeoIP.Enabled {
			// Log GeoIP routing info
			geoipPort := cfg.GeoIP.Port
			if geoipPort == 0 {
				geoipPort = 1221 // Default GeoIP router port
			}
			geoipListen := cfg.GeoIP.Listen
			if geoipListen == "" {
				geoipListen = cfg.Listener.Address
			}
			log.Println("🌐 GeoIP Region Routing Enabled:")
			log.Printf("   Global access: http://%s:%d", geoipListen, geoipPort)
			log.Println("   Region access: use username suffix, e.g. user-us:pass for US region")
			log.Println("   Available region suffixes: jp, kr, us, hk, tw, sg, other")
			log.Println("   Default (no suffix): all nodes pool")
		}
	}

	// DNS topology deliberately avoids upstream_proxy:
	//   1. local  — host stub/UDP (works on WSL + host-net container)
	//   2. udp-1.1.1.1 / udp-8.8.8.8 — direct public resolvers, no detour
	// DoH-via-7890 was removed: health checks + ECH handshakes stampeded the
	// upstream and turned every ECH dial into "fetch ECH config list: 7890 timeout".
	// ECH configs are prefetched into OutboundECHOptions.Config (see ech_cache.go),
	// so runtime DNS is only a last-resort fallback.
	dnsFinal := "local"
	dnsServers := []option.DNSServerOptions{
		{
			Type:    C.DNSTypeLocal,
			Tag:     "local",
			Options: &option.LocalDNSServerOptions{},
		},
		{
			Type: C.DNSTypeUDP,
			Tag:  "udp-cloudflare",
			Options: &option.RemoteDNSServerOptions{
				DNSServerAddressOptions: option.DNSServerAddressOptions{
					Server: "1.1.1.1",
				},
			},
		},
		{
			Type: C.DNSTypeUDP,
			Tag:  "udp-google",
			Options: &option.RemoteDNSServerOptions{
				DNSServerAddressOptions: option.DNSServerAddressOptions{
					Server: "8.8.8.8",
				},
			},
		},
	}
	route.DefaultDomainResolver = &option.DomainResolveOptions{Server: dnsFinal}

	opts := option.Options{
		Log:       &option.LogOptions{Level: strings.ToLower(cfg.LogLevel)},
		DNS:       &option.DNSOptions{RawDNSOptions: option.RawDNSOptions{Servers: dnsServers, Final: dnsFinal}},
		Inbounds:  inbounds,
		Outbounds: outbounds,
		Route:     &route,
		Experimental: &option.ExperimentalOptions{
			ClashAPI: &option.ClashAPIOptions{
				ExternalController: cfg.Management.ClashAPIListen,
			},
		},
	}
	return opts, nil
}

func buildPoolInbound(cfg *config.Config) (option.Inbound, error) {
	listenAddr, err := parseAddr(cfg.Listener.Address)
	if err != nil {
		return option.Inbound{}, fmt.Errorf("parse listener address: %w", err)
	}
	inboundOptions := &option.HTTPMixedInboundOptions{
		ListenOptions: option.ListenOptions{
			Listen:     listenAddr,
			ListenPort: cfg.Listener.Port,
		},
	}
	if cfg.Listener.Username != "" {
		inboundOptions.Users = []auth.User{{
			Username: cfg.Listener.Username,
			Password: cfg.Listener.Password,
		}}
	}
	inbound := option.Inbound{
		Type:    C.TypeMixed,
		Tag:     "http-in",
		Options: inboundOptions,
	}
	return inbound, nil
}

func applyOutboundDetour(outbound *option.Outbound, detour string) {
	if outbound == nil || outbound.Options == nil || detour == "" {
		return
	}
	if wrapper, ok := outbound.Options.(option.DialerOptionsWrapper); ok {
		dialerOptions := wrapper.TakeDialerOptions()
		dialerOptions.Detour = detour
		wrapper.ReplaceDialerOptions(dialerOptions)
	}
}

func shouldBypassUpstreamProxy(rawURI string, bypass config.UpstreamProxyBypassConfig) bool {
	scheme := nodeScheme(rawURI)
	if scheme == "" {
		return false
	}
	for _, protocol := range bypass.Protocols {
		if strings.EqualFold(strings.TrimSpace(protocol), scheme) {
			return true
		}
	}
	return false
}

func nodeScheme(rawURI string) string {
	parsed, err := url.Parse(rawURI)
	if err == nil && parsed.Scheme != "" {
		return strings.ToLower(parsed.Scheme)
	}
	for _, prefix := range []string{"hysteria2://", "hy2://"} {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURI)), prefix) {
			return strings.TrimSuffix(prefix, "://")
		}
	}
	return ""
}

func buildNodeOutbound(tag, rawURI string, skipCertVerify bool) (option.Outbound, error) {
	outbound, err := parseNodeOutbound(tag, rawURI, skipCertVerify)
	if err != nil {
		return option.Outbound{}, err
	}
	if tls, ok := outbound.Options.(option.OutboundTLSOptionsWrapper); ok {
		if err := validateUTLSFingerprint(tls.TakeOutboundTLSOptions()); err != nil {
			return option.Outbound{}, err
		}
	}
	return outbound, nil
}

func validateUTLSFingerprint(tls *option.OutboundTLSOptions) error {
	if tls == nil || !tls.Enabled || tls.UTLS == nil || !tls.UTLS.Enabled {
		return nil
	}
	// Match uTLSClientHelloID in the pinned sing-box version. No TLS client is
	// created here, and rejected input must not be copied into logs.
	switch tls.UTLS.Fingerprint {
	case "", "chrome", "chrome_psk", "chrome_psk_shuffle", "chrome_padding_psk_shuffle", "chrome_pq", "chrome_pq_psk",
		"firefox", "edge", "safari", "360", "qq", "ios", "android", "random", "randomized":
		return nil
	default:
		return errors.New("unsupported uTLS fingerprint")
	}
}

func parseNodeOutbound(tag, rawURI string, skipCertVerify bool) (option.Outbound, error) {
	parsed, err := url.Parse(rawURI)
	if err != nil {
		normalizedURI, normalized := normalizeHysteria2PortHoppingURI(rawURI)
		if !normalized {
			return option.Outbound{}, fmt.Errorf("parse uri: %w", err)
		}
		parsed, err = url.Parse(normalizedURI)
		if err != nil {
			return option.Outbound{}, fmt.Errorf("parse uri: %w", err)
		}
	}
	switch strings.ToLower(parsed.Scheme) {
	case "vless":
		opts, err := buildVLESSOptions(parsed, skipCertVerify)
		if err != nil {
			return option.Outbound{}, err
		}
		return option.Outbound{Type: C.TypeVLESS, Tag: tag, Options: &opts}, nil
	case "hysteria2", "hy2":
		opts, err := buildHysteria2Options(parsed, skipCertVerify)
		if err != nil {
			return option.Outbound{}, err
		}
		return option.Outbound{Type: C.TypeHysteria2, Tag: tag, Options: &opts}, nil
	case "ss", "shadowsocks":
		opts, err := buildShadowsocksOptions(parsed)
		if err != nil {
			return option.Outbound{}, err
		}
		return option.Outbound{Type: C.TypeShadowsocks, Tag: tag, Options: &opts}, nil
	case "trojan":
		opts, err := buildTrojanOptions(parsed, skipCertVerify)
		if err != nil {
			return option.Outbound{}, err
		}
		return option.Outbound{Type: C.TypeTrojan, Tag: tag, Options: &opts}, nil
	case "anytls":
		opts, err := buildAnyTLSOptions(parsed, skipCertVerify)
		if err != nil {
			return option.Outbound{}, err
		}
		return option.Outbound{Type: C.TypeAnyTLS, Tag: tag, Options: &opts}, nil
	case "tuic":
		opts, err := buildTUICOptions(parsed, skipCertVerify)
		if err != nil {
			return option.Outbound{}, err
		}
		return option.Outbound{Type: C.TypeTUIC, Tag: tag, Options: &opts}, nil
	case "vmess":
		opts, err := buildVMessOptions(rawURI, skipCertVerify)
		if err != nil {
			return option.Outbound{}, err
		}
		return option.Outbound{Type: C.TypeVMess, Tag: tag, Options: &opts}, nil
	case "socks5", "socks5h", "socks":
		opts, err := buildSOCKSOptions(parsed)
		if err != nil {
			return option.Outbound{}, err
		}
		return option.Outbound{Type: C.TypeSOCKS, Tag: tag, Options: &opts}, nil
	case "http", "https":
		opts, err := buildHTTPProxyOptions(parsed, skipCertVerify)
		if err != nil {
			return option.Outbound{}, err
		}
		return option.Outbound{Type: C.TypeHTTP, Tag: tag, Options: &opts}, nil
	default:
		return option.Outbound{}, fmt.Errorf("unsupported scheme %q", parsed.Scheme)
	}
}

func buildVLESSOptions(u *url.URL, skipCertVerify bool) (option.VLESSOutboundOptions, error) {
	uuid := u.User.Username()
	if uuid == "" {
		return option.VLESSOutboundOptions{}, errors.New("vless uri missing uuid in userinfo")
	}
	server, port, err := hostPort(u, 443)
	if err != nil {
		return option.VLESSOutboundOptions{}, err
	}
	query := u.Query()

	// Pre-validate flow - reject unsupported XTLS flows
	if flow := query.Get("flow"); flow != "" {
		unsupportedFlows := []string{"xtls-rprx-direct", "xtls-rprx-origin", "xtls-rprx-splice"}
		flowLower := strings.ToLower(flow)
		for _, unsupported := range unsupportedFlows {
			if flowLower == unsupported {
				return option.VLESSOutboundOptions{}, fmt.Errorf("unsupported flow: %s (deprecated XTLS)", flow)
			}
		}
	}

	opts := option.VLESSOutboundOptions{
		UUID:          uuid,
		ServerOptions: option.ServerOptions{Server: server, ServerPort: uint16(port)},
		Network:       option.NetworkList(""),
	}
	if flow := query.Get("flow"); flow != "" {
		opts.Flow = flow
	}
	packetEncoding := query.Get("packetEncoding")
	if packetEncoding == "" {
		packetEncoding = query.Get("packet_encoding")
	}
	// Vision flow commonly expects xudp packet encoding; many share links omit it.
	if packetEncoding == "" && strings.Contains(strings.ToLower(query.Get("flow")), "vision") {
		packetEncoding = "xudp"
	}
	if packetEncoding != "" {
		// sing-box 只接受 "packetaddr"/"xudp"；其他取值会使 sing-box 在格式化
		// 自身错误信息时 panic（它会对 *string 做字符串化）。在此拒绝未知值，
		// 让该节点被干净跳过而不是拖垮整个进程。
		switch packetEncoding {
		case "packetaddr", "xudp":
			opts.PacketEncoding = &packetEncoding
		default:
			return option.VLESSOutboundOptions{}, fmt.Errorf("unsupported packetEncoding: %s", packetEncoding)
		}
	}
	if transport, err := buildV2RayTransport(query); err != nil {
		return option.VLESSOutboundOptions{}, err
	} else if transport != nil {
		opts.Transport = transport
	}
	if tlsOptions, err := buildTLSOptions(query, skipCertVerify); err != nil {
		return option.VLESSOutboundOptions{}, err
	} else if tlsOptions != nil {
		opts.OutboundTLSOptionsContainer = option.OutboundTLSOptionsContainer{TLS: tlsOptions}
	}
	return opts, nil
}

func buildHysteria2Options(u *url.URL, skipCertVerify bool) (option.Hysteria2OutboundOptions, error) {
	password := u.User.String()
	server, port, hopPorts, err := hysteria2HostPort(u, 443)
	if err != nil {
		return option.Hysteria2OutboundOptions{}, err
	}
	query := u.Query()
	hopPorts = appendUniqueStrings(hopPorts, parseHysteria2Ports(query.Get("ports"))...)
	hopPorts = appendUniqueStrings(hopPorts, parseHysteria2Ports(query.Get("server_ports"))...)
	hopPorts = appendUniqueStrings(hopPorts, parseHysteria2Ports(query.Get("mport"))...)
	opts := option.Hysteria2OutboundOptions{
		ServerOptions: option.ServerOptions{Server: server, ServerPort: uint16(port)},
		Password:      password,
	}
	if len(hopPorts) > 0 {
		opts.ServerPorts = badoption.Listable[string](hopPorts)
	}
	if hopInterval := query.Get("hop_interval"); hopInterval != "" {
		d, err := time.ParseDuration(hopInterval)
		if err != nil {
			return option.Hysteria2OutboundOptions{}, fmt.Errorf("invalid hop_interval %q: %w", hopInterval, err)
		}
		opts.HopInterval = badoption.Duration(d)
	} else if hopInterval := query.Get("hopInterval"); hopInterval != "" {
		d, err := time.ParseDuration(hopInterval)
		if err != nil {
			return option.Hysteria2OutboundOptions{}, fmt.Errorf("invalid hopInterval %q: %w", hopInterval, err)
		}
		opts.HopInterval = badoption.Duration(d)
	}
	if up := query.Get("upMbps"); up != "" {
		opts.UpMbps = atoiDefault(up)
	} else if up := query.Get("up"); up != "" {
		opts.UpMbps = atoiDefault(up)
	}
	if down := query.Get("downMbps"); down != "" {
		opts.DownMbps = atoiDefault(down)
	} else if down := query.Get("down"); down != "" {
		opts.DownMbps = atoiDefault(down)
	}
	if obfs := query.Get("obfs"); obfs != "" {
		opts.Obfs = &option.Hysteria2Obfs{Type: obfs, Password: query.Get("obfs-password")}
	}
	opts.OutboundTLSOptionsContainer = option.OutboundTLSOptionsContainer{TLS: hysteriaTLSOptions(server, query, skipCertVerify)}
	return opts, nil
}

func hysteriaTLSOptions(host string, query url.Values, skipCertVerify bool) *option.OutboundTLSOptions {
	tlsOptions := &option.OutboundTLSOptions{
		Enabled:    true,
		ServerName: host,
		Insecure:   skipCertVerify,
	}
	if sni := query.Get("sni"); sni != "" {
		tlsOptions.ServerName = sni
	}
	insecure := query.Get("insecure")
	if insecure == "" {
		insecure = query.Get("allowInsecure")
	}
	if insecure != "" {
		tlsOptions.Insecure = insecure == "1" || strings.EqualFold(insecure, "true")
	}
	if alpn := query.Get("alpn"); alpn != "" {
		tlsOptions.ALPN = badoption.Listable[string](strings.Split(alpn, ","))
	}
	fp := query.Get("fp")
	if fp == "" {
		fp = query.Get("fingerprint")
	}
	if fp != "" {
		tlsOptions.UTLS = &option.OutboundUTLSOptions{Enabled: true, Fingerprint: fp}
	}
	return tlsOptions
}

// isECHEnabled reports whether the share-link / Clash-derived query enables ECH.
// Accepts: "1"/"true"/"yes"/"on", or any non-empty value that is not an explicit
// disable token. Share links may carry mihomo-style payloads such as
// "cloudflare-ech.com+https://doh.pub/dns-query"; sing-box only needs Enabled.
func isECHEnabled(query url.Values) bool {
	v := strings.TrimSpace(query.Get("ech"))
	if v == "" {
		return false
	}
	switch strings.ToLower(v) {
	case "0", "false", "no", "off", "disable", "disabled":
		return false
	default:
		return true
	}
}

func buildTLSOptions(query url.Values, skipCertVerify bool) (*option.OutboundTLSOptions, error) {
	security := strings.ToLower(query.Get("security"))
	if security == "" || security == "none" {
		return nil, nil
	}
	tlsOptions := &option.OutboundTLSOptions{Enabled: true, Insecure: skipCertVerify}
	if sni := query.Get("sni"); sni != "" {
		tlsOptions.ServerName = sni
	}
	insecure := query.Get("allowInsecure")
	if insecure == "" {
		insecure = query.Get("insecure")
	}
	if insecure != "" {
		tlsOptions.Insecure = insecure == "1" || strings.EqualFold(insecure, "true")
	}
	if alpn := query.Get("alpn"); alpn != "" {
		tlsOptions.ALPN = badoption.Listable[string](strings.Split(alpn, ","))
	}
	fp := query.Get("fp")
	if fp != "" {
		tlsOptions.UTLS = &option.OutboundUTLSOptions{Enabled: true, Fingerprint: fp}
	}
	if isECHEnabled(query) {
		// Prefer a pre-fetched PEM config so handshake never depends on live
		// DoH through upstream_proxy. Empty Config remains as a last-resort
		// fallback when cache miss + offline DNS both fail.
		echOpts := &option.OutboundECHOptions{Enabled: true}
		sni := tlsOptions.ServerName
		if sni == "" {
			sni = echSNIFromQuery(query, "")
		}
		if sni != "" {
			if pemBody, err := getECHCache().GetOrFetch(sni); err == nil && pemBody != "" {
				echOpts.Config = pemToConfigLines(pemBody)
			} else if err != nil {
				log.Printf("[ech] cache miss for sni=%s: %v (runtime DNS fallback)", sni, err)
			}
		}
		tlsOptions.ECH = echOpts
	}
	if security == "reality" {
		pbk := query.Get("pbk")
		if pbk == "" {
			pbk = query.Get("publicKey")
		}
		if pbk == "" {
			pbk = query.Get("public_key")
		}
		// Validate reality public key - must be valid base64 and 32 bytes (43-44 chars base64)
		if pbk == "" {
			return nil, fmt.Errorf("reality security requires public_key (pbk parameter)")
		}
		// Try to decode the public key to validate it
		decoded, err := base64.RawURLEncoding.DecodeString(pbk)
		if err != nil {
			decoded, err = base64.StdEncoding.DecodeString(pbk)
			if err != nil {
				return nil, fmt.Errorf("invalid reality public_key: %w", err)
			}
		}
		if len(decoded) != 32 {
			return nil, fmt.Errorf("invalid reality public_key: expected 32 bytes, got %d", len(decoded))
		}
		sid := query.Get("sid")
		if sid == "" {
			sid = query.Get("shortId")
		}
		if sid == "" {
			sid = query.Get("short_id")
		}
		tlsOptions.Reality = &option.OutboundRealityOptions{Enabled: true, PublicKey: pbk, ShortID: sid}
		// Reality requires uTLS; use default fingerprint if not specified
		if tlsOptions.UTLS == nil {
			if fp == "" {
				fp = "chrome"
			}
			tlsOptions.UTLS = &option.OutboundUTLSOptions{Enabled: true, Fingerprint: fp}
		}
	}
	return tlsOptions, nil
}

func buildV2RayTransport(query url.Values) (*option.V2RayTransportOptions, error) {
	transportType := strings.ToLower(query.Get("type"))
	if transportType == "" || transportType == "tcp" {
		return nil, nil
	}

	// Pre-validate transport type - reject unsupported types early
	unsupportedTransports := map[string]bool{
		"kcp":  true,
		"raw":  true,
		"quic": true, // sing-box doesn't support QUIC as V2Ray transport
	}
	if unsupportedTransports[transportType] {
		return nil, fmt.Errorf("unsupported transport type: %s", transportType)
	}

	options := &option.V2RayTransportOptions{Type: transportType}
	switch transportType {
	case C.V2RayTransportTypeWebsocket:
		wsPath := query.Get("path")
		// 解析 path 中的 early data 参数，如 /path?ed=2048
		if idx := strings.Index(wsPath, "?ed="); idx != -1 {
			edPart := wsPath[idx+4:]
			wsPath = wsPath[:idx]
			// 解析 ed 值
			edValue := edPart
			if ampIdx := strings.Index(edPart, "&"); ampIdx != -1 {
				edValue = edPart[:ampIdx]
			}
			if ed, err := strconv.Atoi(edValue); err == nil && ed > 0 {
				options.WebsocketOptions.MaxEarlyData = uint32(ed)
				options.WebsocketOptions.EarlyDataHeaderName = "Sec-WebSocket-Protocol"
			}
		}
		options.WebsocketOptions.Path = wsPath
		if host := query.Get("host"); host != "" {
			options.WebsocketOptions.Headers = badoption.HTTPHeader{"Host": {host}}
		}
	case C.V2RayTransportTypeHTTP:
		options.HTTPOptions.Path = query.Get("path")
		if host := query.Get("host"); host != "" {
			options.HTTPOptions.Host = badoption.Listable[string]{host}
		}
	case C.V2RayTransportTypeGRPC:
		options.GRPCOptions.ServiceName = query.Get("serviceName")
	case C.V2RayTransportTypeHTTPUpgrade:
		options.HTTPUpgradeOptions.Path = query.Get("path")
	case "xhttp":
		// XHTTP is not supported by sing-box, fallback to HTTPUpgrade
		log.Printf("⚠️  XHTTP transport not supported by sing-box, falling back to HTTPUpgrade")
		options.Type = C.V2RayTransportTypeHTTPUpgrade
		options.HTTPUpgradeOptions.Path = query.Get("path")
		if host := query.Get("host"); host != "" {
			options.HTTPUpgradeOptions.Headers = badoption.HTTPHeader{"Host": {host}}
		}
	default:
		return nil, fmt.Errorf("unsupported transport type %q", transportType)
	}
	return options, nil
}

func buildShadowsocksOptions(u *url.URL) (option.ShadowsocksOutboundOptions, error) {
	server, port, err := hostPort(u, 8388)
	if err != nil {
		return option.ShadowsocksOutboundOptions{}, err
	}

	// Decode the base64-encoded cipher and credential from userinfo.
	userInfo := u.User.String()
	decoded, err := base64.RawURLEncoding.DecodeString(userInfo)
	if err != nil {
		// Try standard base64
		decoded, err = base64.StdEncoding.DecodeString(userInfo)
		if err != nil {
			return option.ShadowsocksOutboundOptions{}, fmt.Errorf("decode shadowsocks userinfo: %w", err)
		}
	}

	parts := strings.SplitN(string(decoded), ":", 2)
	if len(parts) != 2 {
		return option.ShadowsocksOutboundOptions{}, errors.New("shadowsocks userinfo format must be method:password")
	}

	method := normalizeShadowsocksMethod(parts[0])
	password := parts[1]

	opts := option.ShadowsocksOutboundOptions{
		ServerOptions: option.ServerOptions{Server: server, ServerPort: uint16(port)},
		Method:        method,
		Password:      password,
	}

	query := u.Query()
	if plugin := query.Get("plugin"); plugin != "" {
		// sing-box library mode doesn't support external plugins like v2ray-plugin
		// These require the plugin binary to be installed separately
		return option.ShadowsocksOutboundOptions{}, fmt.Errorf("shadowsocks plugin not supported: %s (requires external binary)", plugin)
	}

	return opts, nil
}

func buildTrojanOptions(u *url.URL, skipCertVerify bool) (option.TrojanOutboundOptions, error) {
	password := u.User.Username()
	if password == "" {
		return option.TrojanOutboundOptions{}, errors.New("trojan uri missing password in userinfo")
	}

	server, port, err := hostPort(u, 443)
	if err != nil {
		return option.TrojanOutboundOptions{}, err
	}

	query := u.Query()
	opts := option.TrojanOutboundOptions{
		ServerOptions: option.ServerOptions{Server: server, ServerPort: uint16(port)},
		Password:      password,
		Network:       option.NetworkList(""),
	}

	// Parse TLS options
	if tlsOptions, err := buildTrojanTLSOptions(query, skipCertVerify); err != nil {
		return option.TrojanOutboundOptions{}, err
	} else if tlsOptions != nil {
		opts.OutboundTLSOptionsContainer = option.OutboundTLSOptionsContainer{TLS: tlsOptions}
	}

	// Parse transport options
	if transport, err := buildV2RayTransport(query); err != nil {
		return option.TrojanOutboundOptions{}, err
	} else if transport != nil {
		opts.Transport = transport
	}

	return opts, nil
}

func buildAnyTLSOptions(u *url.URL, skipCertVerify bool) (option.AnyTLSOutboundOptions, error) {
	password := u.User.Username()
	if password == "" {
		password, _ = u.User.Password()
	}

	server, port, err := hostPort(u, 443)
	if err != nil {
		return option.AnyTLSOutboundOptions{}, err
	}

	query := u.Query()
	opts := option.AnyTLSOutboundOptions{
		ServerOptions: option.ServerOptions{Server: server, ServerPort: uint16(port)},
		Password:      password,
	}

	// Parse TLS options. Share links often omit security=tls but still pass sni/fp/alpn.
	qTLS := query
	if strings.TrimSpace(qTLS.Get("security")) == "" {
		qTLS = cloneQuery(query)
		qTLS.Set("security", "tls")
	}
	if tlsOptions, err := buildTLSOptions(qTLS, skipCertVerify); err != nil {
		return option.AnyTLSOutboundOptions{}, err
	} else if tlsOptions != nil {
		opts.OutboundTLSOptionsContainer = option.OutboundTLSOptionsContainer{TLS: tlsOptions}
	} else {
		// AnyTLS defaults to TLS enabled.
		tlsOptions := &option.OutboundTLSOptions{
			Enabled:    true,
			ServerName: server,
			Insecure:   skipCertVerify,
		}
		if sni := query.Get("sni"); sni != "" {
			tlsOptions.ServerName = sni
		}
		insecure := query.Get("allowInsecure")
		if insecure == "" {
			insecure = query.Get("insecure")
		}
		if insecure != "" {
			tlsOptions.Insecure = insecure == "1" || strings.EqualFold(insecure, "true")
		}
		if fp := query.Get("fp"); fp != "" {
			tlsOptions.UTLS = &option.OutboundUTLSOptions{Enabled: true, Fingerprint: fp}
		}
		if alpn := query.Get("alpn"); alpn != "" {
			tlsOptions.ALPN = badoption.Listable[string](strings.Split(alpn, ","))
		}
		opts.OutboundTLSOptionsContainer = option.OutboundTLSOptionsContainer{TLS: tlsOptions}
	}

	return opts, nil
}

func buildTUICOptions(u *url.URL, skipCertVerify bool) (option.TUICOutboundOptions, error) {
	uuid := u.User.Username()
	password, _ := u.User.Password()

	server, port, err := hostPort(u, 443)
	if err != nil {
		return option.TUICOutboundOptions{}, err
	}

	query := u.Query()
	opts := option.TUICOutboundOptions{
		ServerOptions: option.ServerOptions{Server: server, ServerPort: uint16(port)},
		UUID:          uuid,
		Password:      password,
	}

	// Congestion control (bbr, cubic, new_reno)
	if cc := query.Get("congestion_control"); cc != "" {
		opts.CongestionControl = cc
	}

	// UDP relay mode (native, quic)
	if udpMode := query.Get("udp_relay_mode"); udpMode != "" {
		opts.UDPRelayMode = udpMode
	}

	// TLS options (TUIC always uses TLS)
	tlsOptions := &option.OutboundTLSOptions{
		Enabled:    true,
		ServerName: server,
		Insecure:   skipCertVerify,
	}
	if sni := query.Get("sni"); sni != "" {
		tlsOptions.ServerName = sni
	}
	insecure := query.Get("allowInsecure")
	if insecure == "" {
		insecure = query.Get("insecure")
	}
	if insecure != "" {
		tlsOptions.Insecure = insecure == "1" || strings.EqualFold(insecure, "true")
	}
	if alpn := query.Get("alpn"); alpn != "" {
		tlsOptions.ALPN = badoption.Listable[string](strings.Split(alpn, ","))
	}
	opts.OutboundTLSOptionsContainer = option.OutboundTLSOptionsContainer{TLS: tlsOptions}

	return opts, nil
}

// vmessJSON represents the JSON structure of a VMess URI
type vmessJSON struct {
	V    interface{} `json:"v"`    // Version, can be string or int
	PS   string      `json:"ps"`   // Remarks/name
	Add  string      `json:"add"`  // Server address
	Port interface{} `json:"port"` // Server port, can be string or int
	ID   string      `json:"id"`   // UUID
	Aid  interface{} `json:"aid"`  // Alter ID, can be string or int
	Scy  string      `json:"scy"`  // Security/cipher
	Net  string      `json:"net"`  // Network type (tcp, ws, etc.)
	Type string      `json:"type"` // Header type
	Host string      `json:"host"` // Host header
	Path string      `json:"path"` // Path
	TLS  string      `json:"tls"`  // TLS (tls or empty)
	SNI  string      `json:"sni"`  // SNI
	ALPN string      `json:"alpn"` // ALPN
	FP   string      `json:"fp"`   // Fingerprint
}

func (v *vmessJSON) GetPort() int {
	switch p := v.Port.(type) {
	case float64:
		return int(p)
	case int:
		return p
	case string:
		port, _ := strconv.Atoi(p)
		return port
	}
	return 443
}

func (v *vmessJSON) GetAlterId() int {
	switch a := v.Aid.(type) {
	case float64:
		return int(a)
	case int:
		return a
	case string:
		aid, _ := strconv.Atoi(a)
		return aid
	}
	return 0
}

func buildVMessOptions(rawURI string, skipCertVerify bool) (option.VMessOutboundOptions, error) {
	// Remove vmess:// prefix
	encoded := strings.TrimPrefix(rawURI, "vmess://")

	// Try to decode as base64 JSON (standard format)
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		// Try URL-safe base64
		decoded, err = base64.RawURLEncoding.DecodeString(encoded)
		if err != nil {
			// Try as URL format: vmess://uuid@server:port?...
			return buildVMessOptionsFromURL(rawURI, skipCertVerify)
		}
	}

	var vmess vmessJSON
	if err := json.Unmarshal(decoded, &vmess); err != nil {
		return option.VMessOutboundOptions{}, fmt.Errorf("parse vmess json: %w", err)
	}

	if vmess.Add == "" {
		return option.VMessOutboundOptions{}, errors.New("vmess missing server address")
	}
	if vmess.ID == "" {
		return option.VMessOutboundOptions{}, errors.New("vmess missing uuid")
	}

	port := vmess.GetPort()
	if port == 0 {
		port = 443
	}

	opts := option.VMessOutboundOptions{
		ServerOptions: option.ServerOptions{
			Server:     vmess.Add,
			ServerPort: uint16(port),
		},
		UUID:     vmess.ID,
		AlterId:  vmess.GetAlterId(),
		Security: vmess.Scy,
	}

	// Default security
	if opts.Security == "" {
		opts.Security = "auto"
	}

	// Build transport options
	if vmess.Net != "" && vmess.Net != "tcp" {
		transport := &option.V2RayTransportOptions{}
		switch vmess.Net {
		case "ws":
			transport.Type = C.V2RayTransportTypeWebsocket
			wsPath := vmess.Path
			// Handle early data in path
			if idx := strings.Index(wsPath, "?ed="); idx != -1 {
				edPart := wsPath[idx+4:]
				wsPath = wsPath[:idx]
				edValue := edPart
				if ampIdx := strings.Index(edPart, "&"); ampIdx != -1 {
					edValue = edPart[:ampIdx]
				}
				if ed, err := strconv.Atoi(edValue); err == nil && ed > 0 {
					transport.WebsocketOptions.MaxEarlyData = uint32(ed)
					transport.WebsocketOptions.EarlyDataHeaderName = "Sec-WebSocket-Protocol"
				}
			}
			transport.WebsocketOptions.Path = wsPath
			if vmess.Host != "" {
				transport.WebsocketOptions.Headers = badoption.HTTPHeader{"Host": {vmess.Host}}
			}
		case "h2":
			transport.Type = C.V2RayTransportTypeHTTP
			transport.HTTPOptions.Path = vmess.Path
			if vmess.Host != "" {
				transport.HTTPOptions.Host = badoption.Listable[string]{vmess.Host}
			}
		case "grpc":
			transport.Type = C.V2RayTransportTypeGRPC
			transport.GRPCOptions.ServiceName = vmess.Path
		default:
			transport.Type = vmess.Net
		}
		opts.Transport = transport
	}

	// Build TLS options
	if vmess.TLS == "tls" {
		tlsOptions := &option.OutboundTLSOptions{Enabled: true, Insecure: skipCertVerify}
		if vmess.SNI != "" {
			tlsOptions.ServerName = vmess.SNI
		} else if vmess.Host != "" {
			tlsOptions.ServerName = vmess.Host
		}
		if vmess.ALPN != "" {
			tlsOptions.ALPN = badoption.Listable[string](strings.Split(vmess.ALPN, ","))
		}
		if vmess.FP != "" {
			tlsOptions.UTLS = &option.OutboundUTLSOptions{Enabled: true, Fingerprint: vmess.FP}
		}
		opts.OutboundTLSOptionsContainer = option.OutboundTLSOptionsContainer{TLS: tlsOptions}
	}

	return opts, nil
}

func buildVMessOptionsFromURL(rawURI string, skipCertVerify bool) (option.VMessOutboundOptions, error) {
	parsed, err := url.Parse(rawURI)
	if err != nil {
		return option.VMessOutboundOptions{}, fmt.Errorf("parse vmess url: %w", err)
	}

	uuid := parsed.User.Username()
	if uuid == "" {
		return option.VMessOutboundOptions{}, errors.New("vmess uri missing uuid")
	}

	server, port, err := hostPort(parsed, 443)
	if err != nil {
		return option.VMessOutboundOptions{}, err
	}

	query := parsed.Query()
	opts := option.VMessOutboundOptions{
		ServerOptions: option.ServerOptions{
			Server:     server,
			ServerPort: uint16(port),
		},
		UUID:     uuid,
		Security: query.Get("encryption"),
	}

	if opts.Security == "" {
		opts.Security = "auto"
	}

	if aid := query.Get("alterId"); aid != "" {
		opts.AlterId, _ = strconv.Atoi(aid)
	}

	// Build transport
	if transport, err := buildV2RayTransport(query); err != nil {
		return option.VMessOutboundOptions{}, err
	} else if transport != nil {
		opts.Transport = transport
	}

	// Build TLS
	if tlsOptions, err := buildTLSOptions(query, skipCertVerify); err != nil {
		return option.VMessOutboundOptions{}, err
	} else if tlsOptions != nil {
		opts.OutboundTLSOptionsContainer = option.OutboundTLSOptionsContainer{TLS: tlsOptions}
	}

	return opts, nil
}

func buildTrojanTLSOptions(query url.Values, skipCertVerify bool) (*option.OutboundTLSOptions, error) {
	// Trojan always uses TLS by default
	tlsOptions := &option.OutboundTLSOptions{Enabled: true, Insecure: skipCertVerify}

	if sni := query.Get("sni"); sni != "" {
		tlsOptions.ServerName = sni
	}
	if peer := query.Get("peer"); peer != "" && tlsOptions.ServerName == "" {
		tlsOptions.ServerName = peer
	}

	insecure := query.Get("allowInsecure")
	if insecure == "" {
		insecure = query.Get("insecure")
	}
	if insecure != "" {
		tlsOptions.Insecure = insecure == "1" || strings.EqualFold(insecure, "true")
	}

	if alpn := query.Get("alpn"); alpn != "" {
		tlsOptions.ALPN = badoption.Listable[string](strings.Split(alpn, ","))
	}

	if fp := query.Get("fp"); fp != "" {
		tlsOptions.UTLS = &option.OutboundUTLSOptions{Enabled: true, Fingerprint: fp}
	}

	if isECHEnabled(query) {
		echOpts := &option.OutboundECHOptions{Enabled: true}
		sni := tlsOptions.ServerName
		if sni == "" {
			sni = echSNIFromQuery(query, "")
		}
		if sni != "" {
			if pemBody, err := getECHCache().GetOrFetch(sni); err == nil && pemBody != "" {
				echOpts.Config = pemToConfigLines(pemBody)
			} else if err != nil {
				log.Printf("[ech] cache miss for sni=%s: %v (runtime DNS fallback)", sni, err)
			}
		}
		tlsOptions.ECH = echOpts
	}

	return tlsOptions, nil
}

func hostPort(u *url.URL, defaultPort int) (string, int, error) {
	host := u.Hostname()
	if host == "" {
		return "", 0, errors.New("missing host")
	}
	portStr := u.Port()
	if portStr == "" {
		portStr = strconv.Itoa(defaultPort)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, fmt.Errorf("invalid port %q", portStr)
	}
	return host, port, nil
}

func normalizeHysteria2PortHoppingURI(rawURI string) (string, bool) {
	lowerURI := strings.ToLower(rawURI)
	if !strings.HasPrefix(lowerURI, "hysteria2://") && !strings.HasPrefix(lowerURI, "hy2://") {
		return "", false
	}

	schemeSep := strings.Index(rawURI, "://")
	if schemeSep == -1 {
		return "", false
	}

	scheme := rawURI[:schemeSep]
	rest := rawURI[schemeSep+3:]

	fragment := ""
	if idx := strings.Index(rest, "#"); idx != -1 {
		fragment = rest[idx:]
		rest = rest[:idx]
	}

	rawQuery := ""
	if idx := strings.Index(rest, "?"); idx != -1 {
		rawQuery = rest[idx+1:]
		rest = rest[:idx]
	}

	atIdx := strings.LastIndex(rest, "@")
	if atIdx == -1 {
		return "", false
	}
	userInfo := rest[:atIdx]
	authority := rest[atIdx+1:]

	portSep := strings.LastIndex(authority, ":")
	if portSep == -1 {
		return "", false
	}
	host := authority[:portSep]
	rawPort := strings.TrimSpace(authority[portSep+1:])
	if host == "" || rawPort == "" {
		return "", false
	}

	if _, err := strconv.Atoi(rawPort); err == nil {
		return "", false
	}
	if !looksLikeHysteria2PortSet(rawPort) {
		return "", false
	}

	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		values = url.Values{}
	}
	if strings.TrimSpace(values.Get("ports")) == "" && strings.TrimSpace(values.Get("server_ports")) == "" && strings.TrimSpace(values.Get("mport")) == "" {
		values.Set("ports", rawPort)
	}

	normalizedURI := fmt.Sprintf("%s://%s@%s:%d", scheme, userInfo, host, 443)
	if encoded := values.Encode(); encoded != "" {
		normalizedURI += "?" + encoded
	}
	normalizedURI += fragment

	return normalizedURI, true
}

func looksLikeHysteria2PortSet(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		// accept both 21000-21999 and share-link 21000:21999
		if (r >= '0' && r <= '9') || r == '-' || r == ':' || r == ',' {
			continue
		}
		return false
	}
	return true
}

func hysteria2HostPort(u *url.URL, defaultPort int) (string, int, []string, error) {
	host := u.Hostname()
	if host == "" {
		return "", 0, nil, errors.New("missing host")
	}

	port := defaultPort
	var hopPorts []string
	rawPort := strings.TrimSpace(u.Port())
	if rawPort == "" {
		return host, port, hopPorts, nil
	}

	if numericPort, err := strconv.Atoi(rawPort); err == nil {
		return host, numericPort, hopPorts, nil
	}

	hopPorts = append(hopPorts, rawPort)
	return host, port, hopPorts, nil
}

func parseHysteria2Ports(value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	ports := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			ports = append(ports, normalizeHysteria2PortRange(part))
		}
	}
	return ports
}

func normalizeHysteria2PortRange(portRange string) string {
	if strings.Contains(portRange, ":") {
		return portRange
	}
	if strings.Count(portRange, "-") == 1 {
		return strings.Replace(portRange, "-", ":", 1)
	}
	return portRange
}

func appendUniqueStrings(base []string, values ...string) []string {
	if len(values) == 0 {
		return base
	}
	seen := make(map[string]struct{}, len(base))
	for _, item := range base {
		seen[item] = struct{}{}
	}
	for _, item := range values {
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		base = append(base, item)
	}
	return base
}

// normalizeShadowsocksMethod maps common Shadowsocks method aliases to the
// canonical names expected by sing-box.
func normalizeShadowsocksMethod(method string) string {
	aliases := map[string]string{
		"chacha20-poly1305": "chacha20-ietf-poly1305",
		"chacha20":          "chacha20-ietf",
		"auto":              "aes-128-gcm", // "auto" is not valid in sing-box, default to aes-128-gcm
	}
	if canonical, ok := aliases[strings.ToLower(method)]; ok {
		return canonical
	}
	return method
}

func buildSOCKSOptions(u *url.URL) (option.SOCKSOutboundOptions, error) {
	server, port, err := hostPort(u, 1080)
	if err != nil {
		return option.SOCKSOutboundOptions{}, err
	}
	opts := option.SOCKSOutboundOptions{
		ServerOptions: option.ServerOptions{Server: server, ServerPort: uint16(port)},
		Version:       "5",
		Network:       option.NetworkList(""),
	}
	if u.User != nil {
		opts.Username = u.User.Username()
		if pass, ok := u.User.Password(); ok {
			opts.Password = pass
		}
	}
	return opts, nil
}

func buildHTTPProxyOptions(u *url.URL, skipCertVerify bool) (option.HTTPOutboundOptions, error) {
	server, port, err := hostPort(u, 8080)
	if err != nil {
		return option.HTTPOutboundOptions{}, err
	}
	opts := option.HTTPOutboundOptions{
		ServerOptions: option.ServerOptions{Server: server, ServerPort: uint16(port)},
	}
	if u.User != nil {
		opts.Username = u.User.Username()
		if pass, ok := u.User.Password(); ok {
			opts.Password = pass
		}
	}
	if strings.ToLower(u.Scheme) == "https" {
		opts.OutboundTLSOptionsContainer = option.OutboundTLSOptionsContainer{
			TLS: &option.OutboundTLSOptions{
				Enabled:    true,
				ServerName: u.Hostname(),
				Insecure:   skipCertVerify,
			},
		}
	}
	return opts, nil
}

func parseAddr(value string) (*badoption.Addr, error) {
	addr := strings.TrimSpace(value)
	if addr == "" {
		return nil, nil
	}
	parsed, err := netip.ParseAddr(addr)
	if err != nil {
		return nil, err
	}
	bad := badoption.Addr(parsed)
	return &bad, nil
}

func sanitizeTag(name string) string {
	lower := strings.ToLower(name)
	lower = strings.TrimSpace(lower)
	if lower == "" {
		return ""
	}
	segments := strings.FieldsFunc(lower, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
	result := strings.Join(segments, "-")
	result = strings.Trim(result, "-")
	return result
}

func atoiDefault(value string) int {
	if strings.HasSuffix(value, "mbps") {
		value = strings.TrimSuffix(value, "mbps")
	}
	if strings.HasSuffix(value, "Mbps") {
		value = strings.TrimSuffix(value, "Mbps")
	}
	v, _ := strconv.Atoi(value)
	return v
}

// debugLogLevel reports whether the configured log level requests verbose
// output. Only "debug" and "trace" enable the per-node banners; warn/info
// keep a one-line summary instead.
func debugLogLevel(level string) bool {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug", "trace":
		return true
	}
	return false
}

// printProxyLinks prints connection information for the enabled entry-point
// modes. 完整横幅（含每节点 3 行清单与分隔线）只在 debug/trace 级别输出，
// 避免每次构建/重载向日志灌入约 3 行/节点的低信息密度内容；默认级别只打印
// 每个入口模式一行摘要。
func printProxyLinks(cfg *config.Config, metadata map[string]poolout.MemberMeta) {
	showPoolEntry := cfg.Mode == "pool" || cfg.Mode == "hybrid"
	showMultiPort := cfg.Mode == "multi-port" || cfg.Mode == "hybrid"

	if !debugLogLevel(cfg.LogLevel) {
		// 默认级别：一行摘要。不打印本地监听口令，口令仍可从配置文件读取。
		if showPoolEntry {
			log.Printf("🌐 Pool Entry Point: http://%s:%d / socks5://%s:%d", cfg.Listener.Address, cfg.Listener.Port, cfg.Listener.Address, cfg.Listener.Port)
		}
		if showMultiPort {
			log.Printf("🔌 Multi-Port Entry Points: %d nodes", len(cfg.Nodes))
		}
		return
	}

	log.Println("")
	log.Println("📡 Proxy Links:")
	log.Println("═══════════════════════════════════════════════════════════════")

	if showPoolEntry {
		// Pool mode: single entry point for all nodes
		var auth string
		if cfg.Listener.Username != "" {
			auth = fmt.Sprintf("%s:%s@", cfg.Listener.Username, cfg.Listener.Password)
		}
		httpProxyURL := fmt.Sprintf("http://%s%s:%d", auth, cfg.Listener.Address, cfg.Listener.Port)
		socksProxyURL := fmt.Sprintf("socks5://%s%s:%d", auth, cfg.Listener.Address, cfg.Listener.Port)
		log.Printf("🌐 Pool Entry Point:")
		log.Printf("   HTTP:   %s", httpProxyURL)
		log.Printf("   SOCKS5: %s", socksProxyURL)
		log.Println("")
		log.Printf("   Nodes in pool (%d):", len(metadata))
		for _, meta := range metadata {
			log.Printf("   • %s", meta.Name)
		}
		if showMultiPort {
			log.Println("")
		}
	}

	if showMultiPort {
		// Multi-port mode: each node has its own port
		log.Printf("🔌 Multi-Port Entry Points (%d nodes):", len(cfg.Nodes))
		log.Println("")
		for _, node := range cfg.Nodes {
			var auth string
			username := node.Username
			password := node.Password
			if username == "" {
				username = cfg.MultiPort.Username
				password = cfg.MultiPort.Password
			}
			if username != "" {
				auth = fmt.Sprintf("%s:%s@", username, password)
			}
			httpProxyURL := fmt.Sprintf("http://%s%s:%d", auth, cfg.MultiPort.Address, node.Port)
			socksProxyURL := fmt.Sprintf("socks5://%s%s:%d", auth, cfg.MultiPort.Address, node.Port)
			log.Printf("   [%d] %s", node.Port, node.Name)
			log.Printf("       HTTP:   %s", httpProxyURL)
			log.Printf("       SOCKS5: %s", socksProxyURL)
		}
	}

	log.Println("═══════════════════════════════════════════════════════════════")
	log.Println("")
}

func resolveRegionForNode(geoRegion geoip.RegionInfo, labelText, overrideRegion string, hasOverride bool) (string, string) {
	resolvedRegion := geoRegion.Code
	resolvedCountry := geoRegion.Country

	if labelRegion := classifyRegionFromText(labelText); labelRegion != "" {
		resolvedRegion = labelRegion
		resolvedCountry = geoip.RegionName(labelRegion) + " (name matched)"
	}
	if hasOverride {
		resolvedRegion = overrideRegion
		resolvedCountry = geoip.RegionName(overrideRegion) + " (manual)"
	}
	if resolvedRegion == "" {
		resolvedRegion = geoip.RegionOther
	}
	if resolvedCountry == "" {
		if resolvedRegion == geoip.RegionOther {
			resolvedCountry = "Unknown"
		} else {
			resolvedCountry = geoip.RegionName(resolvedRegion)
		}
	}
	return resolvedRegion, resolvedCountry
}

func hasNodeSource(nodes []config.NodeConfig, source config.NodeSource) bool {
	for _, node := range nodes {
		if node.Source == source {
			return true
		}
	}
	return false
}

func classifyRegionFromText(text string) string {
	text = stripRegionClassificationURIs(text)
	candidate := strings.ToLower(strings.TrimSpace(text))
	if candidate == "" {
		return ""
	}
	tokens := make(map[string]struct{})
	for _, part := range strings.FieldsFunc(candidate, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	}) {
		if part != "" {
			tokens[part] = struct{}{}
		}
	}

	cityAliases := map[string][]string{
		geoip.RegionJP: {"tokyo", "东京", "osaka", "大阪"},
		geoip.RegionKR: {"seoul", "首尔"},
		geoip.RegionUS: {"san jose", "ashburn", "los angeles", "圣何塞", "阿什本", "洛杉矶"},
		geoip.RegionIN: {"mumbai", "孟买", "delhi", "德里"},
		geoip.RegionAE: {"dubai", "迪拜"},
		geoip.RegionCH: {"zurich", "苏黎世"},
		geoip.RegionAU: {"sydney", "悉尼", "melbourne", "墨尔本"},
		geoip.RegionDE: {"frankfurt", "法兰克福"},
		geoip.RegionGB: {"london", "伦敦"},
		geoip.RegionCA: {"toronto", "多伦多", "vancouver", "温哥华", "montreal", "蒙特利尔"},
		geoip.RegionFR: {"paris", "巴黎"},
		geoip.RegionVN: {"hanoi", "河内", "ho chi minh", "胡志明"},
		geoip.RegionRU: {"moscow", "莫斯科"},
		geoip.RegionUA: {"kyiv", "kiev", "基辅"},
		geoip.RegionTR: {"istanbul", "伊斯坦布尔"},
		geoip.RegionNG: {"lagos", "拉各斯"},
	}

	for _, region := range geoip.AllRegions() {
		if region == geoip.RegionOther {
			continue
		}
		if _, ok := tokens[region]; ok {
			return region
		}
		for _, alias := range geoip.RegionAliases(region) {
			alias = strings.ToLower(strings.TrimSpace(alias))
			if alias != "" && strings.Contains(candidate, alias) {
				return region
			}
		}
		for _, alias := range cityAliases[region] {
			if strings.Contains(candidate, alias) {
				return region
			}
		}
	}
	return ""
}

func stripRegionClassificationURIs(text string) string {
	parts := strings.Fields(text)
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.Contains(part, "://") {
			if u, err := url.Parse(part); err == nil {
				fragment := strings.TrimSpace(u.Fragment)
				if fragment == "" {
					if decoded, decodeErr := url.QueryUnescape(u.EscapedFragment()); decodeErr == nil {
						fragment = strings.TrimSpace(decoded)
					}
				}
				if fragment != "" {
					kept = append(kept, fragment)
				}
			}
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, " ")
}

func cloneQuery(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vals := range v {
		cp := make([]string, len(vals))
		copy(cp, vals)
		out[k] = cp
	}
	return out
}
