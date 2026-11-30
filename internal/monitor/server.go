package monitor

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	mathrand "math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"easy_proxies/internal/androidports"
	"easy_proxies/internal/cloudflarecheck"
	"easy_proxies/internal/config"
	"easy_proxies/internal/geoip"
	"easy_proxies/internal/nodesource"
	"easy_proxies/internal/quality"
	"easy_proxies/internal/reputation"
	"golang.org/x/sync/semaphore"
)

//go:embed assets
var embeddedFS embed.FS

// Session represents a user session with expiration.
type Session struct {
	Token     string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// NodeManager exposes config node CRUD and reload operations.
type NodeManager interface {
	ListConfigNodes(ctx context.Context) ([]config.NodeConfig, error)
	CreateNode(ctx context.Context, node config.NodeConfig) (config.NodeConfig, error)
	UpdateNode(ctx context.Context, name string, node config.NodeConfig) (config.NodeConfig, error)
	DeleteNode(ctx context.Context, name string) error
	TriggerReload(ctx context.Context) error
	// ApplyUpstreamProxy sets in-memory upstream_proxy and reloads the box (not persisted).
	ApplyUpstreamProxy(ctx context.Context, upstream string) error
}

type reloadStatus struct {
	State         string    `json:"state"`
	StartedAt     time.Time `json:"started_at,omitempty"`
	FinishedAt    time.Time `json:"finished_at,omitempty"`
	DurationMS    int64     `json:"duration_ms,omitempty"`
	ElapsedMS     int64     `json:"elapsed_ms,omitempty"`
	Error         string    `json:"error,omitempty"`
	RequestedBy   string    `json:"requested_by,omitempty"`
	Pending       bool      `json:"reload_pending,omitempty"`
	LocalRevision int       `json:"local_revision,omitempty"`
}

type freeProxyRefreshStatus struct {
	State               string                                `json:"state"`
	StartedAt           time.Time                             `json:"started_at,omitempty"`
	FinishedAt          time.Time                             `json:"finished_at,omitempty"`
	DurationMS          int64                                 `json:"duration_ms"`
	Error               string                                `json:"error,omitempty"`
	Accepted            int                                   `json:"accepted"`
	CacheUpdated        bool                                  `json:"cache_updated"`
	Sources             []config.FreeProxySourceRefreshResult `json:"sources,omitempty"`
	ReloadStarted       bool                                  `json:"reload_started"`
	ReloadStatus        *reloadStatus                         `json:"reload_status,omitempty"`
	RequestedBy         string                                `json:"requested_by,omitempty"`
	Pending             bool                                  `json:"refresh_pending"`
	PendingRequestedBy  string                                `json:"pending_requested_by,omitempty"`
	CachePath           string                                `json:"cache_path,omitempty"`
	CacheMaxAge         string                                `json:"cache_max_age,omitempty"`
	CacheNodeCount      int                                   `json:"cache_node_count"`
	CacheFresh          bool                                  `json:"cache_fresh"`
	CacheCheckedAt      time.Time                             `json:"cache_checked_at,omitempty"`
	CacheEnabled        bool                                  `json:"cache_enabled"`
	RefreshOnStart      bool                                  `json:"refresh_on_start"`
	AutoReload          bool                                  `json:"auto_reload"`
	TotalSources        int                                   `json:"total_sources"`
	EnabledSources      int                                   `json:"enabled_sources"`
	FilterEnabled       bool                                  `json:"filter_enabled"`
	FilterMinTier       string                                `json:"filter_min_tier,omitempty"`
	FilterProbeBudget   int                                   `json:"filter_probe_budget"`
	FilterMaxCandidates int                                   `json:"filter_max_candidates"`
}

// Sentinel errors for node operations.
var (
	ErrNodeNotFound = errors.New("节点不存在")
	ErrNodeConflict = errors.New("节点名称或端口已存在")
	ErrInvalidNode  = errors.New("无效的节点配置")
)

// durationString accepts either Go duration strings ("30s") or the numeric
// nanosecond representation produced when time.Duration is marshaled as JSON.
type durationString struct {
	time.Duration
	Set bool
}

func (d *durationString) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if text == "" || text == "null" {
		d.Duration = 0
		d.Set = false
		return nil
	}
	d.Set = true
	if strings.HasPrefix(text, "\"") {
		var raw string
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			d.Duration = 0
			d.Set = false
			return nil
		}
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return err
		}
		d.Duration = parsed
		return nil
	}
	var nanos int64
	if err := json.Unmarshal(data, &nanos); err != nil {
		return err
	}
	d.Duration = time.Duration(nanos)
	return nil
}

func (d durationString) String() string {
	if d.Duration <= 0 {
		return ""
	}
	return d.Duration.String()
}

type nodesourceSourceConfigRequest struct {
	Name          string         `json:"name"`
	URL           string         `json:"url"`
	File          string         `json:"file"`
	Format        string         `json:"format"`
	DefaultScheme string         `json:"default_scheme"`
	Enabled       *bool          `json:"enabled"`
	Timeout       durationString `json:"timeout"`
	MaxNodes      int            `json:"max_nodes"`
	MaxBytes      int64          `json:"max_bytes"`
}

type freeProxyFilterRequest struct {
	Enabled            bool   `json:"enabled"`
	MinTier            string `json:"min_tier"`
	Workers            int    `json:"workers"`
	Timeout            string `json:"timeout"`
	MaxCandidates      int    `json:"max_candidates"`
	MaxProbeCandidates int    `json:"max_probe_candidates"`
	Probes             struct {
		HTTP  string `json:"http"`
		HTTPS string `json:"https"`
	} `json:"probes"`
}

type freeProxyCacheRequest struct {
	Enabled        *bool  `json:"enabled"`
	Path           string `json:"path"`
	RefreshOnStart *bool  `json:"refresh_on_start"`
	AutoReload     *bool  `json:"auto_reload"`
	Workers        int    `json:"workers"`
	MaxAge         string `json:"max_age"`
}

func positiveDurationString(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	return d.String()
}

func settingsCoreMode(mode string) string {
	mode = normalizeCoreMode(mode)
	if mode == "" {
		return "pool"
	}
	return mode
}

func settingsPoolMode(mode string) string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		return "sequential"
	}
	return mode
}

func settingsPositiveInt(value, fallback int) int {
	if value <= 0 {
		return fallback
	}
	return value
}

func settingsFreeProxySources(sources []nodesource.SourceConfig) []map[string]any {
	return settingsFreeProxySourcesForRole(sources, true)
}

// settingsFreeProxySourcesForRole redacts source URL/file for non-admin callers
// (they may embed tokens). Metadata (name/format/enabled) stays visible.
func settingsFreeProxySourcesForRole(sources []nodesource.SourceConfig, isAdmin bool) []map[string]any {
	out := make([]map[string]any, 0, len(sources))
	for _, source := range sources {
		entry := map[string]any{
			"name":           source.Name,
			"format":         source.Format,
			"default_scheme": source.DefaultScheme,
			"enabled":        source.Enabled,
			"timeout":        positiveDurationString(source.Timeout),
			"max_nodes":      source.MaxNodes,
			"max_bytes":      source.MaxBytes,
		}
		if isAdmin {
			entry["url"] = source.URL
			entry["file"] = source.File
		} else {
			entry["url"] = ""
			entry["file"] = ""
			entry["url_set"] = strings.TrimSpace(source.URL) != ""
			entry["file_set"] = strings.TrimSpace(source.File) != ""
		}
		out = append(out, entry)
	}
	return out
}

func hasNestedJSONKey(raw map[string]json.RawMessage, objectKey, fieldKey string) bool {
	data, ok := raw[objectKey]
	if !ok {
		return false
	}
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(data, &nested); err != nil {
		return false
	}
	_, ok = nested[fieldKey]
	return ok
}

func hasDoubleNestedJSONKey(raw map[string]json.RawMessage, objectKey, nestedKey, fieldKey string) bool {
	data, ok := raw[objectKey]
	if !ok {
		return false
	}
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(data, &nested); err != nil {
		return false
	}
	data, ok = nested[nestedKey]
	if !ok {
		return false
	}
	var child map[string]json.RawMessage
	if err := json.Unmarshal(data, &child); err != nil {
		return false
	}
	_, ok = child[fieldKey]
	return ok
}

func isAllowedCoreMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "pool", "multi-port", "multi_port", "hybrid":
		return true
	default:
		return false
	}
}

func normalizeCoreMode(mode string) string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "multi_port" {
		return "multi-port"
	}
	return mode
}

func isAllowedPoolMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "sequential", "random", "balance", "latency", "round_robin", "least_failures":
		return true
	default:
		return false
	}
}

func isAllowedFreeProxySourceFormat(format string) bool {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "auto", "txt", "text", "plain", "json":
		return true
	default:
		return false
	}
}

func isAllowedFreeProxyDefaultScheme(scheme string) bool {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "", "http", "https", "socks4", "socks5":
		return true
	default:
		return false
	}
}

func isAllowedFreeProxyMinTier(tier string) bool {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "", "http_basic", "http_basic_only", "simple_web", "simple_web_scraping", "web", "recommended", "general_web":
		return true
	default:
		return false
	}
}

func sourceConfigsFromRequest(in []nodesourceSourceConfigRequest) ([]nodesource.SourceConfig, error) {
	out := make([]nodesource.SourceConfig, 0, len(in))
	for _, item := range in {
		cfg := nodesource.SourceConfig{
			Name:          strings.TrimSpace(item.Name),
			URL:           strings.TrimSpace(item.URL),
			File:          strings.TrimSpace(item.File),
			Format:        strings.TrimSpace(item.Format),
			DefaultScheme: strings.TrimSpace(item.DefaultScheme),
			Enabled:       item.Enabled,
			MaxNodes:      item.MaxNodes,
			MaxBytes:      item.MaxBytes,
		}
		if cfg.Name == "" && cfg.URL == "" && cfg.File == "" {
			continue
		}
		label := cfg.Name
		if label == "" {
			label = cfg.URL
		}
		if label == "" {
			label = cfg.File
		}
		if cfg.EnabledValue() && cfg.URL == "" && cfg.File == "" {
			return nil, fmt.Errorf("免费代理源 %q 启用时必须填写 URL 或文件路径", label)
		}
		if !isAllowedFreeProxySourceFormat(cfg.Format) {
			return nil, fmt.Errorf("免费代理源 %q 的 format 不支持: %s", label, cfg.Format)
		}
		if !isAllowedFreeProxyDefaultScheme(cfg.DefaultScheme) {
			return nil, fmt.Errorf("免费代理源 %q 的 default_scheme 不支持: %s", label, cfg.DefaultScheme)
		}
		if item.Timeout.Set {
			if item.Timeout.Duration <= 0 {
				return nil, fmt.Errorf("免费代理源 %q 的超时时间必须大于 0", label)
			}
			cfg.Timeout = item.Timeout.Duration
		}
		if item.MaxNodes < 0 {
			return nil, fmt.Errorf("免费代理源 %q 的 max_nodes 不能为负数", label)
		}
		if item.MaxBytes < 0 {
			return nil, fmt.Errorf("免费代理源 %q 的 max_bytes 不能为负数", label)
		}
		if cfg.URL != "" {
			if err := validateHTTPURL("免费代理源地址", cfg.URL); err != nil {
				return nil, err
			}
		}
		out = append(out, cfg)
	}
	return out, nil
}

func freeProxyFilterFromRequest(req *freeProxyFilterRequest, fallback nodesource.FilterConfig, raw map[string]json.RawMessage) nodesource.FilterConfig {
	if req == nil {
		return fallback
	}
	out := fallback
	if hasNestedJSONKey(raw, "free_proxy_filter", "enabled") {
		out.Enabled = req.Enabled
	}
	if hasNestedJSONKey(raw, "free_proxy_filter", "min_tier") {
		out.MinTier = strings.TrimSpace(req.MinTier)
	}
	if hasNestedJSONKey(raw, "free_proxy_filter", "workers") {
		out.Workers = req.Workers
	}
	if hasNestedJSONKey(raw, "free_proxy_filter", "max_candidates") {
		out.MaxCandidates = req.MaxCandidates
	}
	if hasNestedJSONKey(raw, "free_proxy_filter", "max_probe_candidates") {
		out.MaxProbeCandidates = req.MaxProbeCandidates
	}
	if hasNestedJSONKey(raw, "free_proxy_filter", "timeout") && req.Timeout != "" {
		if d, err := time.ParseDuration(req.Timeout); err == nil {
			out.Timeout = d
		}
	}
	if hasNestedJSONKey(raw, "free_proxy_filter", "probes") {
		if hasDoubleNestedJSONKey(raw, "free_proxy_filter", "probes", "http") {
			out.Probes.HTTP = strings.TrimSpace(req.Probes.HTTP)
		}
		if hasDoubleNestedJSONKey(raw, "free_proxy_filter", "probes", "https") {
			out.Probes.HTTPS = strings.TrimSpace(req.Probes.HTTPS)
		}
	}
	return out
}

func freeProxyCacheFromRequest(req *freeProxyCacheRequest, fallback config.FreeProxyCacheConfig, raw map[string]json.RawMessage) config.FreeProxyCacheConfig {
	if req == nil {
		return fallback
	}
	out := fallback
	if hasNestedJSONKey(raw, "free_proxy_cache", "enabled") {
		out.Enabled = req.Enabled
	}
	if hasNestedJSONKey(raw, "free_proxy_cache", "path") {
		out.Path = strings.TrimSpace(req.Path)
	}
	if hasNestedJSONKey(raw, "free_proxy_cache", "refresh_on_start") {
		out.RefreshOnStart = req.RefreshOnStart
	}
	if hasNestedJSONKey(raw, "free_proxy_cache", "auto_reload") {
		out.AutoReload = req.AutoReload
	}
	if hasNestedJSONKey(raw, "free_proxy_cache", "workers") {
		out.Workers = req.Workers
	}
	if hasNestedJSONKey(raw, "free_proxy_cache", "max_age") && req.MaxAge != "" {
		if d, err := time.ParseDuration(req.MaxAge); err == nil {
			out.MaxAge = d
		}
	}
	return out
}

// SubscriptionRefresher interface for subscription manager.
type SubscriptionRefresher interface {
	RefreshNow() error
	Status() SubscriptionStatus
	UpdateConfig(urls []string, enabled bool, interval time.Duration)
	UpdateConfigAndRefresh(urls []string, enabled bool, interval time.Duration) error
}

// SubscriptionStatus represents subscription refresh status.
type SubscriptionStatus struct {
	LastRefresh   time.Time `json:"last_refresh"`
	NextRefresh   time.Time `json:"next_refresh"`
	NodeCount     int       `json:"node_count"`
	LastError     string    `json:"last_error,omitempty"`
	RefreshCount  int       `json:"refresh_count"`
	IsRefreshing  bool      `json:"is_refreshing"`
	NodesModified bool      `json:"nodes_modified"` // True if nodes.txt was modified since last refresh
}

// Server exposes HTTP endpoints for monitoring.
type Server struct {
	cfg     Config
	cfgMu   sync.RWMutex   // 保护动态配置字段
	cfgSrc  *config.Config // 可持久化的配置对象
	mgr     *Manager
	srv     *http.Server
	handler http.Handler
	serveMu sync.Mutex
	logger  *log.Logger

	// Session management
	sessionMu   sync.RWMutex
	sessions    map[string]*Session
	sessionTTL  time.Duration
	sessionPath string // durable session file path; set under cfgMu only

	// Concurrency control
	probeSem *semaphore.Weighted

	subRefresher SubscriptionRefresher
	nodeMgr      NodeManager
	repChecker   *reputation.Checker
	cfChecker    *cloudflarecheck.Checker
	qualitySvc   *quality.Service

	reloadMu        sync.Mutex
	reloadState     string
	reloadStatus    reloadStatus
	reloadPending   bool
	reloadPendingBy string

	freeProxyRefreshMu               sync.Mutex
	freeProxyRefreshState            string
	freeProxyRefreshStatus           freeProxyRefreshStatus
	freeProxyRefreshRunningSignature string
	freeProxyRefreshPending          bool
	freeProxyRefreshPendingBy        string
	freeProxyRefreshPendingSignature string
	freeProxyRefreshPendingConfig    *config.Config

	qualityMu      sync.Mutex
	qualityStop    chan struct{}
	qualityRunning bool
	qualityConfig  config.QualityCheckConfig

	// upstreamHealth is C0 observability for upstream_proxy reachability.
	upstreamHealth upstreamHealthState
}

// NewServer constructs a server; it can be nil when disabled.
func NewServer(cfg Config, mgr *Manager, logger *log.Logger) *Server {
	if !cfg.Enabled || mgr == nil {
		return nil
	}
	if logger == nil {
		logger = log.Default()
	}

	// Calculate max concurrent probes
	maxConcurrentProbes := int64(runtime.NumCPU() * 4)
	if maxConcurrentProbes < 10 {
		maxConcurrentProbes = 10
	}

	s := &Server{
		cfg:        cfg,
		mgr:        mgr,
		logger:     logger,
		sessions:   make(map[string]*Session),
		sessionTTL: 30 * 24 * time.Hour, // long-lived local login; persisted on disk
		probeSem:   semaphore.NewWeighted(maxConcurrentProbes),
		repChecker: reputation.NewChecker(),
		cfChecker:  cloudflarecheck.NewChecker(),
	}
	s.applyQualityRuntimeConfig(nil)
	s.qualitySvc = quality.NewService(quality.ServiceOptions{TargetSource: newMonitorQualityTargetSource(s), QuickRunner: monitorQualityRunner{s: s}, CloudflareRunner: monitorQualityRunner{s: s}, ReputationRunner: monitorQualityRunner{s: s}})

	// Restore durable sessions (if any) then start cleanup.
	s.loadSessionsFromDisk()
	go s.cleanupExpiredSessions()

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/auth", s.handleAuth)
	mux.HandleFunc("/api/auth/status", s.handleAuthStatus)
	mux.HandleFunc("/api/auth/password", s.withRole("admin", s.handleAuthPassword))

	// read: list/fetch proxies and status. admin: full management.
	// withRole("admin") is a superset of read; withAuth remains as admin alias.
	// settings: GET is read (keys redacted); PUT requires admin (enforced in handler).
	mux.HandleFunc("/api/settings", s.withRole("read", s.handleSettings))
	mux.HandleFunc("/api/management/api-keys", s.withRole("admin", s.handleManagementAPIKeys))
	mux.HandleFunc("/api/nodes", s.withRole("read", s.handleNodes))
	s.registerLocalSources(mux)
	mux.HandleFunc("/api/nodes/config", s.withRole("admin", s.handleConfigNodes))
	mux.HandleFunc("/api/nodes/config/", s.withRole("admin", s.handleConfigNodeItem))
	mux.HandleFunc("/api/nodes/probe-all", s.withRole("admin", s.handleProbeAll))
	mux.HandleFunc("/api/nodes/", s.withRole("admin", s.handleNodeAction))
	mux.HandleFunc("/api/debug", s.withRole("read", s.handleDebug))
	mux.HandleFunc("/api/export", s.withRole("admin", s.handleExport))
	mux.HandleFunc("/api/extractor", s.withRole("read", s.handleExtractor))
	mux.HandleFunc("/api/reputation/ip", s.withRole("read", s.handleReputationIP))
	mux.HandleFunc("/api/reputation/check", s.withRole("admin", s.handleReputationCheck))
	mux.HandleFunc("/api/reputation/cache", s.withRole("read", s.handleReputationCache))
	mux.HandleFunc("/api/cloudflare/check", s.withRole("admin", s.handleCloudflareCheck))
	mux.HandleFunc("/api/cloudflare/cache", s.withRole("read", s.handleCloudflareCache))
	mux.HandleFunc("/api/quality/jobs", s.withRole("admin", s.handleQualityJobs))
	// Job status/results are read; cancel is admin-checked inside the handler.
	mux.HandleFunc("/api/quality/jobs/", s.withRole("read", s.handleQualityJobItem))
	mux.HandleFunc("/api/subscription/status", s.withRole("read", s.handleSubscriptionStatus))
	mux.HandleFunc("/api/subscription/refresh", s.withRole("admin", s.handleSubscriptionRefresh))
	mux.HandleFunc("/api/subscription/config", s.withRole("admin", s.handleSubscriptionConfig))
	mux.HandleFunc("/api/reload", s.withRole("admin", s.handleReload))
	mux.HandleFunc("/api/reload/status", s.withRole("read", s.handleReloadStatus))
	mux.HandleFunc("/api/free-proxy/refresh", s.withRole("admin", s.handleFreeProxyRefresh))
	mux.HandleFunc("/api/free-proxy/refresh/status", s.withRole("read", s.handleFreeProxyRefreshStatus))
	mux.HandleFunc("/api/traffic", s.withRole("read", s.handleTraffic))
	mux.HandleFunc("/api/logs", s.withRole("read", s.handleLogs))
	s.handler = s.withCORS(defaultAPIContentType(mux))
	s.srv = &http.Server{Addr: cfg.Listen, Handler: s.handler}
	return s
}

func defaultAPIContentType(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") && w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json")
		}
		next.ServeHTTP(w, r)
	})
}

// SetSubscriptionRefresher sets the subscription refresher for API endpoints.
func (s *Server) SetSubscriptionRefresher(sr SubscriptionRefresher) {
	if s != nil {
		s.subRefresher = sr
	}
}

// SetNodeManager enables config-node CRUD endpoints.
func (s *Server) SetNodeManager(nm NodeManager) {
	if s != nil {
		s.nodeMgr = nm
	}
}

// SetConfig binds the persistable config object for settings API.
func (s *Server) SetConfig(cfg *config.Config) {
	if s == nil {
		return
	}
	s.cfgMu.Lock()
	// Preserve subscription config from previous cfgSrc if new config has none
	if cfg != nil && s.cfgSrc != nil {
		if len(cfg.Subscriptions) == 0 && len(s.cfgSrc.Subscriptions) > 0 {
			cfg.Subscriptions = s.cfgSrc.Subscriptions
		}
		if cfg.SubscriptionRefresh.Interval == 0 && s.cfgSrc.SubscriptionRefresh.Interval > 0 {
			cfg.SubscriptionRefresh = s.cfgSrc.SubscriptionRefresh
		}
	}
	s.cfgSrc = cfg
	s.updateSessionStorePathLocked()
	if cfg != nil {
		s.cfg.ExternalIP = cfg.ExternalIP
		s.cfg.ProbeTarget = cfg.Management.ProbeTarget
		s.cfg.Password = cfg.Management.Password
		s.cfg.SkipCertVerify = cfg.SkipCertVerify
		s.cfg.APIKeys = append([]config.APIKeyConfig(nil), cfg.Management.APIKeys...)
		s.cfg.CORSOrigins = append([]string(nil), cfg.Management.CORSOrigins...)
		// Sync proxy credentials based on mode
		if cfg.Mode == "multi-port" || cfg.Mode == "hybrid" {
			s.cfg.ProxyUsername = cfg.MultiPort.Username
			s.cfg.ProxyPassword = cfg.MultiPort.Password
		} else {
			s.cfg.ProxyUsername = cfg.Listener.Username
			s.cfg.ProxyPassword = cfg.Listener.Password
		}
	}
	s.cfgMu.Unlock()
	// Path is known now (volume-backed config dir); restore durable sessions.
	s.loadSessionsFromDisk()
	s.applyQualityRuntimeConfig(cfg)
	go s.ensureQualityScheduler()
}

func (s *Server) applyQualityRuntimeConfig(cfg *config.Config) {
	if s == nil {
		return
	}
	if cfg == nil {
		s.cfgMu.RLock()
		cfg = s.cfgSrc
		s.cfgMu.RUnlock()
	}
	q := config.QualityCheckConfig{}.Normalized()
	if cfg != nil {
		q = cfg.QualityCheck.Normalized()
	}
	var cache *cloudflarecheck.Cache
	if s.cfChecker != nil {
		cache = s.cfChecker.Cache()
	}
	s.cfChecker = cloudflarecheck.NewChecker(
		cloudflarecheck.WithTimeout(q.CloudflareTimeout),
		cloudflarecheck.WithMaxConcurrency(q.CloudflareConcurrency),
		cloudflarecheck.WithCache(cache),
	)
}

func copySourceConfigs(in []nodesource.SourceConfig) []nodesource.SourceConfig {
	if len(in) == 0 {
		return nil
	}
	out := make([]nodesource.SourceConfig, len(in))
	copy(out, in)
	return out
}

func copyStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if strings.TrimSpace(a[i]) != strings.TrimSpace(b[i]) {
			return false
		}
	}
	return true
}

func coreReloadSignature(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	type signature struct {
		Mode                string
		Listener            config.ListenerConfig
		MultiPort           config.MultiPortConfig
		AndroidProxy        config.AndroidProxyConfig
		Pool                config.PoolConfig
		GeoIP               config.GeoIPConfig
		Nodes               []config.NodeConfig
		FreeProxySources    []nodesource.SourceConfig
		FreeProxyMaxNodes   int
		FreeProxyFilter     nodesource.FilterConfig
		FreeProxyCache      config.FreeProxyCacheConfig
		NodesFile           string
		SkipCertVerify      bool
		UpstreamProxy       string
		UpstreamProxyBypass config.UpstreamProxyBypassConfig
		ClashAPIListen      string
		LogLevel            string
	}
	sig := signature{
		Mode:                cfg.Mode,
		Listener:            cfg.Listener,
		MultiPort:           cfg.MultiPort,
		AndroidProxy:        cfg.AndroidProxy,
		Pool:                cfg.Pool,
		GeoIP:               cfg.GeoIP,
		Nodes:               cloneConfigNodes(cfg.Nodes),
		FreeProxySources:    copySourceConfigs(cfg.FreeProxySources),
		FreeProxyMaxNodes:   cfg.FreeProxyMaxNodes,
		FreeProxyFilter:     cfg.FreeProxyFilter,
		FreeProxyCache:      cfg.FreeProxyCache,
		NodesFile:           cfg.NodesFile,
		SkipCertVerify:      cfg.SkipCertVerify,
		UpstreamProxy:       cfg.UpstreamProxy,
		UpstreamProxyBypass: cfg.UpstreamProxyBypass,
		ClashAPIListen:      cfg.Management.ClashAPIListen,
		LogLevel:            cfg.LogLevel,
	}
	data, _ := json.Marshal(sig)
	return string(data)
}

func freeProxyRefreshSignature(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	type signature struct {
		FreeProxySources  []nodesource.SourceConfig
		FreeProxyMaxNodes int
		FreeProxyFilter   nodesource.FilterConfig
		FreeProxyCache    config.FreeProxyCacheConfig
	}
	sig := signature{
		FreeProxySources:  copySourceConfigs(cfg.FreeProxySources),
		FreeProxyMaxNodes: cfg.FreeProxyMaxNodes,
		FreeProxyFilter:   cfg.FreeProxyFilter,
		FreeProxyCache:    cfg.FreeProxyCache,
	}
	data, _ := json.Marshal(sig)
	return string(data)
}

func freeProxyRefreshConfigSnapshot(cfg *config.Config) *config.Config {
	if cfg == nil {
		return nil
	}
	snapshot := &config.Config{
		FreeProxySources:  copySourceConfigs(cfg.FreeProxySources),
		FreeProxyMaxNodes: cfg.FreeProxyMaxNodes,
		FreeProxyFilter:   cfg.FreeProxyFilter,
		FreeProxyCache:    cfg.FreeProxyCache,
	}
	snapshot.SetFilePath(cfg.FilePath())
	return snapshot
}

func cloneConfigNodes(in []config.NodeConfig) []config.NodeConfig {
	if len(in) == 0 {
		return nil
	}
	out := make([]config.NodeConfig, len(in))
	copy(out, in)
	return out
}

func (s *Server) currentReloadStatus() reloadStatus {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	status := s.reloadStatus
	if status.State == "" {
		status.State = "idle"
	}
	if status.State == "running" && !status.StartedAt.IsZero() {
		status.ElapsedMS = time.Since(status.StartedAt).Milliseconds()
	}
	status.Pending = s.reloadPending
	return status
}

func (s *Server) startAsyncReload(requestedBy string) (reloadStatus, bool, error) {
	if s.nodeMgr == nil {
		return reloadStatus{}, false, errors.New("节点管理未启用")
	}
	now := time.Now()
	s.reloadMu.Lock()
	if s.reloadState == "running" {
		s.reloadPending = true
		s.reloadPendingBy = requestedBy
		status := s.reloadStatus
		status.Pending = true
		s.reloadMu.Unlock()
		return status, false, nil
	}
	s.reloadState = "running"
	s.reloadPending = false
	s.reloadPendingBy = ""
	s.reloadStatus = reloadStatus{
		State:       "running",
		StartedAt:   now,
		RequestedBy: requestedBy,
	}
	status := s.reloadStatus
	s.reloadMu.Unlock()

	go s.runAsyncReload(now)

	return status, true, nil
}

func (s *Server) runAsyncReload(started time.Time) {
	err := s.nodeMgr.TriggerReload(context.Background())
	finished := time.Now()
	var nextRequestedBy string
	s.reloadMu.Lock()
	s.reloadStatus.FinishedAt = finished
	s.reloadStatus.DurationMS = finished.Sub(started).Milliseconds()
	if err != nil {
		s.reloadState = "failed"
		s.reloadStatus.State = "failed"
		s.reloadStatus.Error = err.Error()
		s.reloadPending = false
		s.reloadPendingBy = ""
		s.reloadStatus.Pending = false
		s.reloadMu.Unlock()
		if s.logger != nil {
			s.logger.Printf("❌ async reload failed: %v", err)
		}
		return
	}
	if s.reloadPending {
		nextRequestedBy = s.reloadPendingBy
		if strings.TrimSpace(nextRequestedBy) == "" {
			nextRequestedBy = s.reloadStatus.RequestedBy
		}
		now := time.Now()
		s.reloadPending = false
		s.reloadPendingBy = ""
		s.reloadState = "running"
		s.reloadStatus = reloadStatus{
			State:       "running",
			StartedAt:   now,
			RequestedBy: nextRequestedBy,
		}
		s.reloadMu.Unlock()
		if s.logger != nil {
			s.logger.Printf("async reload completed in %dms; running queued reload requested_by=%s", finished.Sub(started).Milliseconds(), nextRequestedBy)
		}
		go s.runAsyncReload(now)
		return
	}
	s.reloadState = "succeeded"
	s.reloadStatus.State = "succeeded"
	s.reloadStatus.Error = ""
	s.reloadStatus.Pending = false
	s.reloadMu.Unlock()
	if s.logger != nil {
		s.logger.Printf("✅ async reload completed in %dms", finished.Sub(started).Milliseconds())
	}
}

func hasEnabledFreeProxySourceConfigs(sources []nodesource.SourceConfig) bool {
	for _, source := range sources {
		if source.EnabledValue() {
			return true
		}
	}
	return false
}

func freeProxyRefreshable(cfg *config.Config) bool {
	if cfg == nil || !hasEnabledFreeProxySourceConfigs(cfg.FreeProxySources) {
		return false
	}
	cache := cfg.FreeProxyCache.Normalized(cfg.FilePath(), len(cfg.FreeProxySources) > 0)
	return cache.EnabledValue()
}

func countFreeProxyCacheFile(path string) (int, bool) {
	path = strings.TrimSpace(path)
	if path == "" {
		return 0, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	count := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count, true
}

func (s *Server) enrichFreeProxyRefreshStatus(status freeProxyRefreshStatus) freeProxyRefreshStatus {
	s.cfgMu.RLock()
	cfg := s.cfgSrc
	var cache config.FreeProxyCacheConfig
	if cfg != nil {
		cache = cfg.FreeProxyCache.Normalized(cfg.FilePath(), len(cfg.FreeProxySources) > 0)
		status.TotalSources = len(cfg.FreeProxySources)
		for _, src := range cfg.FreeProxySources {
			if src.Enabled == nil || *src.Enabled {
				status.EnabledSources++
			}
		}
		filter := cfg.FreeProxyFilter.Normalized()
		status.FilterEnabled = filter.Enabled
		status.FilterMinTier = filter.MinTier
		status.FilterProbeBudget = filter.MaxProbeCandidates
		status.FilterMaxCandidates = filter.MaxCandidates
	}
	s.cfgMu.RUnlock()
	if cfg == nil {
		return status
	}
	status.CachePath = cache.Path
	status.CacheMaxAge = cache.MaxAge.String()
	status.CacheEnabled = cache.EnabledValue()
	status.RefreshOnStart = cache.RefreshOnStartValue()
	status.AutoReload = cache.AutoReloadValue()
	status.CacheCheckedAt = time.Now()
	if count, ok := countFreeProxyCacheFile(cache.Path); ok {
		status.CacheNodeCount = count
		if info, err := os.Stat(cache.Path); err == nil && cache.MaxAge > 0 {
			status.CacheFresh = time.Since(info.ModTime()) <= cache.MaxAge
		}
	}
	return status
}

func (s *Server) currentFreeProxyRefreshStatus() freeProxyRefreshStatus {
	s.freeProxyRefreshMu.Lock()
	status := s.freeProxyRefreshStatus
	status.Pending = s.freeProxyRefreshPending
	status.PendingRequestedBy = s.freeProxyRefreshPendingBy
	s.freeProxyRefreshMu.Unlock()
	if status.State == "" {
		status.State = "idle"
	}
	if status.ReloadStarted {
		reload := s.currentReloadStatus()
		status.ReloadStatus = &reload
	}
	return s.enrichFreeProxyRefreshStatus(status)
}

func (s *Server) setFreeProxyRefreshStatus(status freeProxyRefreshStatus) freeProxyRefreshStatus {
	s.freeProxyRefreshMu.Lock()
	if s.freeProxyRefreshStatus.State != "running" {
		s.freeProxyRefreshStatus = status
		s.freeProxyRefreshPending = false
		s.freeProxyRefreshPendingBy = ""
		status.Pending = false
		status.PendingRequestedBy = ""
	} else {
		status = s.freeProxyRefreshStatus
		status.Pending = s.freeProxyRefreshPending
		status.PendingRequestedBy = s.freeProxyRefreshPendingBy
	}
	s.freeProxyRefreshMu.Unlock()
	if status.State == "" {
		status.State = "idle"
	}
	return s.enrichFreeProxyRefreshStatus(status)
}

func (s *Server) startFreeProxyRefresh(requestedBy string) (freeProxyRefreshStatus, bool, error) {
	s.cfgMu.RLock()
	cfg := freeProxyRefreshConfigSnapshot(s.cfgSrc)
	s.cfgMu.RUnlock()
	if cfg == nil {
		return freeProxyRefreshStatus{}, false, errors.New("配置存储未初始化")
	}
	if len(cfg.FreeProxySources) == 0 {
		status := freeProxyRefreshStatus{State: "idle", RequestedBy: requestedBy}
		return s.setFreeProxyRefreshStatus(status), false, nil
	}
	cache := cfg.FreeProxyCache.Normalized(cfg.FilePath(), len(cfg.FreeProxySources) > 0)
	if !cache.EnabledValue() {
		status := freeProxyRefreshStatus{State: "disabled", RequestedBy: requestedBy}
		return s.setFreeProxyRefreshStatus(status), false, nil
	}
	if !hasEnabledFreeProxySourceConfigs(cfg.FreeProxySources) {
		status := freeProxyRefreshStatus{State: "idle", RequestedBy: requestedBy}
		return s.setFreeProxyRefreshStatus(status), false, nil
	}
	signature := freeProxyRefreshSignature(cfg)

	now := time.Now()
	s.freeProxyRefreshMu.Lock()
	if s.freeProxyRefreshState == "running" {
		if signature != "" && signature != s.freeProxyRefreshRunningSignature {
			s.freeProxyRefreshPending = true
			s.freeProxyRefreshPendingBy = requestedBy
			s.freeProxyRefreshPendingSignature = signature
			s.freeProxyRefreshPendingConfig = cfg
			s.freeProxyRefreshStatus.Pending = true
			s.freeProxyRefreshStatus.PendingRequestedBy = requestedBy
		}
		status := s.freeProxyRefreshStatus
		status.Pending = s.freeProxyRefreshPending
		status.PendingRequestedBy = s.freeProxyRefreshPendingBy
		s.freeProxyRefreshMu.Unlock()
		return s.enrichFreeProxyRefreshStatus(status), false, nil
	}
	s.freeProxyRefreshState = "running"
	s.freeProxyRefreshRunningSignature = signature
	s.freeProxyRefreshPending = false
	s.freeProxyRefreshPendingBy = ""
	s.freeProxyRefreshPendingSignature = ""
	s.freeProxyRefreshPendingConfig = nil
	s.freeProxyRefreshStatus = freeProxyRefreshStatus{
		State:       "running",
		StartedAt:   now,
		RequestedBy: requestedBy,
	}
	status := s.freeProxyRefreshStatus
	s.freeProxyRefreshMu.Unlock()

	go s.runFreeProxyRefresh(cfg, cache, signature, requestedBy, now)

	return status, true, nil
}

func (s *Server) runFreeProxyRefresh(cfg *config.Config, cache config.FreeProxyCacheConfig, signature, requestedBy string, started time.Time) {
	summary, err := cfg.RefreshFreeProxyCacheSummary(context.Background())
	finished := time.Now()
	reloadStarted := false
	var reloadStatusSnapshot *reloadStatus
	shouldReload := summary.CacheUpdated || strings.TrimSpace(requestedBy) == "settings"
	if err == nil && shouldReload && summary.Count > 0 && cache.AutoReloadValue() && s.nodeMgr != nil {
		status, startedReload, reloadErr := s.startAsyncReload("free-proxy-refresh")
		reloadStarted = startedReload
		reloadStatusSnapshot = &status
		if reloadErr != nil && s.logger != nil {
			s.logger.Printf("❌ free proxy refresh auto-reload start failed: %v", reloadErr)
		}
	}

	var nextCfg *config.Config
	var nextSignature string
	var nextRequestedBy string
	var nextStarted time.Time
	var nextCache config.FreeProxyCacheConfig

	s.freeProxyRefreshMu.Lock()
	s.freeProxyRefreshStatus.FinishedAt = finished
	s.freeProxyRefreshStatus.DurationMS = finished.Sub(started).Milliseconds()
	s.freeProxyRefreshStatus.Accepted = summary.Count
	s.freeProxyRefreshStatus.CacheUpdated = summary.CacheUpdated
	s.freeProxyRefreshStatus.Sources = summary.Sources
	s.freeProxyRefreshStatus.ReloadStarted = reloadStarted
	s.freeProxyRefreshStatus.ReloadStatus = reloadStatusSnapshot
	if err != nil {
		s.freeProxyRefreshStatus.State = "failed"
		s.freeProxyRefreshStatus.Error = err.Error()
	} else {
		s.freeProxyRefreshStatus.State = "succeeded"
		s.freeProxyRefreshStatus.Error = ""
	}

	if s.freeProxyRefreshPending && s.freeProxyRefreshPendingConfig != nil {
		nextCfg = s.freeProxyRefreshPendingConfig
		nextSignature = s.freeProxyRefreshPendingSignature
		nextRequestedBy = s.freeProxyRefreshPendingBy
		if strings.TrimSpace(nextRequestedBy) == "" {
			nextRequestedBy = s.freeProxyRefreshStatus.RequestedBy
		}
		nextStarted = time.Now()
		nextCache = nextCfg.FreeProxyCache.Normalized(nextCfg.FilePath(), len(nextCfg.FreeProxySources) > 0)
		s.freeProxyRefreshPending = false
		s.freeProxyRefreshPendingBy = ""
		s.freeProxyRefreshPendingSignature = ""
		s.freeProxyRefreshPendingConfig = nil
		s.freeProxyRefreshState = "running"
		s.freeProxyRefreshRunningSignature = nextSignature
		s.freeProxyRefreshStatus = freeProxyRefreshStatus{
			State:       "running",
			StartedAt:   nextStarted,
			RequestedBy: nextRequestedBy,
		}
		s.freeProxyRefreshMu.Unlock()
		if s.logger != nil {
			level := "completed"
			if err != nil {
				level = "failed"
			}
			s.logger.Printf("free proxy refresh %s in %dms; running queued refresh requested_by=%s", level, finished.Sub(started).Milliseconds(), nextRequestedBy)
		}
		go s.runFreeProxyRefresh(nextCfg, nextCache, nextSignature, nextRequestedBy, nextStarted)
		return
	}

	if err != nil {
		s.freeProxyRefreshState = "failed"
		s.freeProxyRefreshStatus.Pending = false
		s.freeProxyRefreshStatus.PendingRequestedBy = ""
		s.freeProxyRefreshRunningSignature = ""
		s.freeProxyRefreshMu.Unlock()
		if s.logger != nil {
			s.logger.Printf("❌ free proxy refresh failed: %v", err)
		}
		return
	}
	s.freeProxyRefreshState = "succeeded"
	s.freeProxyRefreshStatus.Pending = false
	s.freeProxyRefreshStatus.PendingRequestedBy = ""
	s.freeProxyRefreshRunningSignature = signature
	durationMS := s.freeProxyRefreshStatus.DurationMS
	accepted := s.freeProxyRefreshStatus.Accepted
	s.freeProxyRefreshMu.Unlock()
	if s.logger != nil {
		s.logger.Printf("✅ free proxy refresh completed in %dms, accepted=%d", durationMS, accepted)
	}
}

// getSettings returns current dynamic settings (thread-safe).
func (s *Server) getSettings() (externalIP, probeTarget string, skipCertVerify bool, logCfg config.LogConfig) {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	logCfg = config.LogConfig{}
	if s.cfgSrc != nil {
		logCfg = s.cfgSrc.Log
	}
	return s.cfg.ExternalIP, s.cfg.ProbeTarget, s.cfg.SkipCertVerify, logCfg
}

// updateSettings updates dynamic settings and persists to config file.
func (s *Server) updateSettings(externalIP, probeTarget string, skipCertVerify bool, logCfg *config.LogConfig, geoipEnabled bool) error {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()

	s.cfg.ExternalIP = externalIP
	s.cfg.ProbeTarget = probeTarget
	s.cfg.SkipCertVerify = skipCertVerify

	if s.cfgSrc == nil {
		return errors.New("配置存储未初始化")
	}

	s.cfgSrc.ExternalIP = externalIP
	s.cfgSrc.Management.ProbeTarget = probeTarget
	s.cfgSrc.SkipCertVerify = skipCertVerify

	// GeoIP settings
	s.cfgSrc.GeoIP.Enabled = geoipEnabled
	if geoipEnabled && s.cfgSrc.GeoIP.DatabasePath == "" {
		s.cfgSrc.GeoIP.DatabasePath = "./GeoLite2-Country.mmdb"
		s.cfgSrc.GeoIP.AutoUpdateEnabled = true
		s.cfgSrc.GeoIP.AutoUpdateInterval = 24 * time.Hour
	}

	if logCfg != nil {
		s.cfgSrc.Log.Output = logCfg.Output
		if logCfg.MaxSize > 0 {
			s.cfgSrc.Log.MaxSize = logCfg.MaxSize
		}
		if logCfg.MaxBackups > 0 {
			s.cfgSrc.Log.MaxBackups = logCfg.MaxBackups
		}
		if logCfg.MaxAge > 0 {
			s.cfgSrc.Log.MaxAge = logCfg.MaxAge
		}
		s.cfgSrc.Log.Compress = logCfg.Compress
	}

	if err := s.cfgSrc.SaveSettings(); err != nil {
		return fmt.Errorf("保存配置失败: %w", err)
	}
	return nil
}

// Start launches the HTTP server.
func (s *Server) Start(ctx context.Context) {
	if s == nil || s.srv == nil {
		return
	}
	if err := s.startHTTPServer(s.cfg.Listen); err != nil {
		s.logger.Printf("❌ Monitor server error: %v", err)
		return
	}
	s.ensureQualityScheduler()
	s.StartUpstreamHealthLoop(20 * time.Second)

	go func() {
		<-ctx.Done()
		s.StopUpstreamHealthLoop()
		s.Shutdown(context.Background())
	}()
}

func (s *Server) startHTTPServer(addr string) error {
	if strings.TrimSpace(addr) == "" {
		return errors.New("monitor listen address is empty")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	server := &http.Server{Addr: ln.Addr().String(), Handler: s.handler}
	s.serveMu.Lock()
	s.srv = server
	s.cfg.Listen = ln.Addr().String()
	s.serveMu.Unlock()
	s.logger.Printf("Starting monitor server on %s", ln.Addr().String())
	go func() {
		if err := server.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Printf("❌ Monitor server error: %v", err)
		}
	}()
	s.logger.Printf("✅ Monitor server started on http://%s", ln.Addr().String())
	return nil
}

func (s *Server) rebindHTTPServer(addr string) (string, bool, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", false, errors.New("management listen address is empty")
	}
	s.serveMu.Lock()
	current := ""
	old := s.srv
	if old != nil {
		current = old.Addr
	}
	if current == addr {
		s.serveMu.Unlock()
		return current, false, nil
	}
	s.serveMu.Unlock()

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return current, false, fmt.Errorf("listen %s: %w", addr, err)
	}
	server := &http.Server{Addr: ln.Addr().String(), Handler: s.handler}

	s.serveMu.Lock()
	old = s.srv
	s.srv = server
	s.cfg.Listen = ln.Addr().String()
	s.serveMu.Unlock()

	s.logger.Printf("Rebinding monitor server from %s to %s", current, ln.Addr().String())
	go func() {
		if err := server.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Printf("❌ Monitor server error: %v", err)
		}
	}()
	if old != nil {
		go func() {
			time.Sleep(500 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = old.Shutdown(ctx)
		}()
	}
	return ln.Addr().String(), true, nil
}

// Shutdown stops the server gracefully.
func (s *Server) Shutdown(ctx context.Context) {
	if s == nil || s.srv == nil {
		return
	}
	s.stopQualityScheduler()
	if s.qualitySvc != nil {
		_ = s.qualitySvc.Shutdown(ctx)
	}
	s.serveMu.Lock()
	srv := s.srv
	s.serveMu.Unlock()
	if srv != nil {
		_ = srv.Shutdown(ctx)
	}
}

func (s *Server) ensureQualityScheduler() {
	if s == nil {
		return
	}
	s.cfgMu.RLock()
	cfg := s.cfgSrc
	if cfg == nil || !cfg.QualityCheck.Enabled {
		s.cfgMu.RUnlock()
		s.stopQualityScheduler()
		return
	}
	q := cfg.QualityCheck.Normalized()
	s.cfgMu.RUnlock()
	if !isAllowedMonitorRegion(q.Region) {
		s.stopQualityScheduler()
		s.logger.Printf("⚠️ quality check scheduler disabled: invalid region %q", q.Region)
		return
	}

	s.qualityMu.Lock()
	defer s.qualityMu.Unlock()
	if s.qualityRunning && s.qualityConfig == q {
		return
	}
	if s.qualityStop != nil {
		close(s.qualityStop)
	}
	stop := make(chan struct{})
	s.qualityStop = stop
	s.qualityRunning = true
	s.qualityConfig = q
	go s.qualityLoop(stop, q)
}

func (s *Server) stopQualityScheduler() {
	s.qualityMu.Lock()
	defer s.qualityMu.Unlock()
	if s.qualityStop != nil {
		close(s.qualityStop)
		s.qualityStop = nil
	}
	s.qualityRunning = false
	s.qualityConfig = config.QualityCheckConfig{}
}

func (s *Server) qualityLoop(stop <-chan struct{}, q config.QualityCheckConfig) {
	s.logger.Printf("quality check scheduler enabled: interval=%s region=%s count=%d", q.Interval, q.Region, q.Count)
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-stop:
			return
		case <-timer.C:
			s.runScheduledQualityCheck(q)
			timer.Reset(q.Interval)
		}
	}
}

func (s *Server) runScheduledQualityCheck(q config.QualityCheckConfig) {
	q = q.Normalized()
	ctx, cancel := context.WithTimeout(context.Background(), maxDuration(q.Interval/2, 2*time.Minute))
	defer cancel()
	count := q.Count
	region := q.Region
	if !isAllowedMonitorRegion(region) {
		s.logger.Printf("⚠️ scheduled quality check skipped: invalid region %q", region)
		return
	}

	var retryTags map[string]bool
	if q.RetryFailed {
		retryTags = failedCloudflareTags(s.cfChecker.CacheList())
		if len(retryTags) == 0 {
			retryTags = nil
		}
	}
	cfTargets, err := s.buildCloudflareTargets(region, "", count, q.IncludeUnavailable, retryTags)
	if err != nil {
		s.logger.Printf("⚠️ scheduled CF check skipped: %v", err)
	} else {
		if q.RetryFailed {
			for _, target := range cfTargets {
				key := target.NodeTag
				if key == "" {
					key = fmt.Sprintf("%s:%d", target.Host, target.Port)
				}
				s.cfChecker.DeleteCache(key)
			}
		}
		cfResults := s.cfChecker.CheckTargets(ctx, cfTargets)
		s.logger.Printf("scheduled CF check completed: checked=%d summary=%v", len(cfResults), summarizeCloudflare(cfResults))
	}

	var repRetryTags map[string]bool
	if q.RetryFailed {
		repRetryTags = failedReputationTags(s.repChecker.NodeResults())
		if len(repRetryTags) == 0 {
			repRetryTags = nil
		}
	}
	repTargets, err := s.buildReputationTargets(region, "", count, q.IncludeUnavailable, repRetryTags)
	if err != nil {
		s.logger.Printf("⚠️ scheduled reputation check skipped: %v", err)
		return
	}
	repResults := s.repChecker.CheckProxies(ctx, repTargets, reputationExpectedCountry(region))
	s.logger.Printf("scheduled reputation check completed: checked=%d summary=%v", len(repResults), summarizeReputation(repResults))
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		http.NotFound(w, r)
		return
	}
	if distFS, err := fs.Sub(embeddedFS, "assets/dist"); err == nil {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "" {
			path = "index.html"
		}
		if data, err := fs.ReadFile(distFS, path); err == nil {
			serveEmbeddedFile(w, path, data)
			return
		}
		if data, err := fs.ReadFile(distFS, "index.html"); err == nil {
			serveEmbeddedFile(w, "index.html", data)
			return
		}
	}
	data, err := embeddedFS.ReadFile("assets/index.html")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	serveEmbeddedFile(w, "index.html", data)
}

func serveEmbeddedFile(w http.ResponseWriter, name string, data []byte) {
	switch {
	case strings.HasSuffix(name, ".html"):
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	case strings.HasSuffix(name, ".js"):
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	case strings.HasSuffix(name, ".css"):
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	case strings.HasSuffix(name, ".svg"):
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	case strings.HasSuffix(name, ".json"):
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
	}
	_, _ = w.Write(data)
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	// Upstream node URIs embed protocol secrets; only admin (session/open/admin key)
	// sees them. Read API keys get an empty uri field.
	revealURI := true
	if p, ok := principalFromRequest(r); ok && !roleAtLeast(p.Role, "admin") {
		revealURI = false
	}
	q := r.URL.Query()
	if !nodesPagedMode(q) {
		// Plain /api/nodes and queries with only unknown parameters keep the
		// legacy response shape, including unchecked nodes that aren't blacklisted.
		filtered := s.mgr.SnapshotFiltered(true)
		allNodes := s.mgr.Snapshot()
		regionStats, regionHealthy, sourceStats := nodeStats(allNodes)
		writeJSON(w, map[string]any{
			"nodes":          redactNodeSnapshots(filtered, revealURI),
			"total_nodes":    len(allNodes),
			"region_stats":   regionStats,
			"region_healthy": regionHealthy,
			"source_stats":   sourceStats,
		})
		return
	}

	allNodes := s.mgr.Snapshot()
	regionStats, regionHealthy, sourceStats := nodeStats(allNodes)
	visibleNodes, availableNodes, portRange := nodeSummaryCounts(allNodes)
	page, ok := parsePositiveIntParam(q, "page", 1)
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid page", "code": "invalid_pagination"})
		return
	}
	pageSize, ok := parsePositiveIntParam(q, "page_size", 100)
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid page_size", "code": "invalid_pagination"})
		return
	}
	if pageSize > 500 {
		pageSize = 500
	}
	if errCode, ok := validateNodeListQuery(q); !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": strings.Replace(errCode, "_", " ", 1), "code": errCode})
		return
	}
	filtered := filterNodeSnapshots(redactNodeSnapshots(allNodes, revealURI), q)
	sortNodeSnapshots(filtered, q.Get("sort"))
	totalFiltered := len(filtered)
	totalPages := 0
	if totalFiltered > 0 {
		totalPages = (totalFiltered + pageSize - 1) / pageSize
		if page > totalPages {
			page = totalPages
		}
	} else {
		page = 1
	}
	summaryOnly, ok := parseOptionalBoolParam(q, "summary_only")
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid summary_only", "code": "invalid_bool"})
		return
	}
	if summaryOnly {
		filtered = nil
	} else {
		start := (page - 1) * pageSize
		if start >= len(filtered) {
			filtered = []Snapshot{}
		} else {
			end := start + pageSize
			if end > len(filtered) {
				end = len(filtered)
			}
			filtered = filtered[start:end]
		}
	}
	writeJSON(w, map[string]any{
		"nodes":          redactNodeSnapshots(filtered, revealURI),
		"total_nodes":    len(allNodes),
		"total_filtered": totalFiltered,
		"page":           page,
		"page_size":      pageSize,
		"total_pages":    totalPages,
		"has_next":       page*pageSize < totalFiltered,
		"visible_nodes":  visibleNodes,
		"available":      availableNodes,
		"port_range":     portRange,
		"region_stats":   regionStats,
		"region_healthy": regionHealthy,
		"source_stats":   sourceStats,
	})
}

// redactNodeSnapshots clears URI and SubscriptionName on a shallow copy when
// revealURI is false. Otherwise it returns the original slice.
func redactNodeSnapshots(nodes []Snapshot, revealURI bool) []Snapshot {
	if revealURI || len(nodes) == 0 {
		return nodes
	}
	out := make([]Snapshot, len(nodes))
	copy(out, nodes)
	for i := range out {
		out[i].URI = ""
		out[i].SubscriptionName = ""
	}
	return out
}

func nodeSummaryCounts(nodes []Snapshot) (visible int, available int, portRange map[string]int) {
	firstPort := 0
	lastPort := 0
	for _, snap := range nodes {
		if !snap.Blacklisted && (!snap.InitialCheckDone || snap.Available) {
			visible++
		}
		if snap.InitialCheckDone && snap.Available && !snap.Blacklisted {
			available++
		}
		port := int(snap.Port)
		if port <= 0 {
			continue
		}
		if firstPort == 0 || port < firstPort {
			firstPort = port
		}
		if port > lastPort {
			lastPort = port
		}
	}
	if firstPort > 0 {
		portRange = map[string]int{"first": firstPort, "last": lastPort}
	}
	return visible, available, portRange
}

func nodesPagedMode(q url.Values) bool {
	if len(q) == 0 {
		return false
	}
	recognized := map[string]struct{}{
		"page": {}, "page_size": {}, "region": {}, "availability": {},
		"latency": {}, "source": {}, "q": {}, "search": {}, "keyword": {},
		"available": {}, "sort": {}, "summary_only": {},
	}
	for key := range q {
		if _, ok := recognized[key]; ok {
			return true
		}
	}
	return false
}

func nodeStats(nodes []Snapshot) (map[string]int, map[string]int, map[string]int) {
	regionStats := make(map[string]int)
	regionHealthy := make(map[string]int)
	sourceStats := make(map[string]int)
	for _, snap := range nodes {
		region := strings.TrimSpace(snap.Region)
		if region == "" {
			region = "other"
		}
		source := strings.TrimSpace(snap.Source)
		if source == "" {
			source = "unknown"
		}
		regionStats[region]++
		sourceStats[source]++
		// Keep primary-source counts unchanged. local_source is also a filter
		// membership count, once per exit even when several local owners refer to it.
		if source != string(config.NodeSourceLocal) && len(snap.LocalSources) > 0 {
			sourceStats[string(config.NodeSourceLocal)]++
		}
		if snap.InitialCheckDone && snap.Available && !snap.Blacklisted {
			regionHealthy[region]++
		}
	}
	return regionStats, regionHealthy, sourceStats
}

func parsePositiveInt(raw string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func parsePositiveIntParam(q url.Values, key string, fallback int) (int, bool) {
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return fallback, true
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}

func parseOptionalBoolParam(q url.Values, key string) (bool, bool) {
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return false, true
	}
	switch strings.ToLower(raw) {
	case "1", "true":
		return true, true
	case "0", "false":
		return false, true
	default:
		return false, false
	}
}

func parseOptionalScopeAllParam(q url.Values) (bool, bool) {
	raw := strings.TrimSpace(q.Get("scope"))
	if raw == "" {
		return false, true
	}
	if strings.EqualFold(raw, "all") {
		return true, true
	}
	return false, false
}

func validateNodeListQuery(q url.Values) (string, bool) {
	region := strings.ToLower(strings.TrimSpace(q.Get("region")))
	if region != "" && !isAllowedMonitorRegion(region) {
		return "invalid_region", false
	}
	if !isAllowedQueryValue(q.Get("source"), "", "all", "subscription", "free_proxy", "inline", "nodes_file", "local_source", "unknown") {
		return "invalid_source", false
	}
	if !isAllowedQueryValue(q.Get("availability"), "", "all", "available", "healthy", "unavailable", "failed", "blacklisted", "unchecked") {
		return "invalid_availability", false
	}
	if q.Get("availability") == "" && strings.TrimSpace(q.Get("available")) != "" {
		if _, ok := parseOptionalBoolParam(q, "available"); !ok {
			return "invalid_availability", false
		}
	}
	if !isAllowedQueryValue(q.Get("latency"), "", "all", "tested", "untested", "fast", "slow") {
		return "invalid_latency", false
	}
	if !isAllowedQueryValue(q.Get("sort"), "", "port", "latency", "name", "region", "source", "latency_desc") {
		return "invalid_sort", false
	}
	return "", true
}

func isAllowedQueryValue(raw string, allowed ...string) bool {
	value := strings.ToLower(strings.TrimSpace(raw))
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}

func filterNodeSnapshots(nodes []Snapshot, q url.Values) []Snapshot {
	region := strings.ToLower(strings.TrimSpace(q.Get("region")))
	source := strings.ToLower(strings.TrimSpace(q.Get("source")))
	availability := nodeListAvailability(q)
	latency := strings.ToLower(strings.TrimSpace(q.Get("latency")))
	search := nodeListSearch(q)

	filtered := make([]Snapshot, 0, len(nodes))
	for _, snap := range nodes {
		snapRegion := strings.ToLower(strings.TrimSpace(snap.Region))
		if snapRegion == "" {
			snapRegion = "other"
		}
		snapSource := strings.ToLower(strings.TrimSpace(snap.Source))
		if snapSource == "" {
			snapSource = "unknown"
		}
		if region != "" && region != "all" && snapRegion != region {
			continue
		}
		if source != "" && source != "all" && snapSource != source && !(source == "local_source" && len(snap.LocalSources) > 0) {
			continue
		}
		switch availability {
		case "", "all":
		case "available", "healthy":
			if !(snap.InitialCheckDone && snap.Available && !snap.Blacklisted) {
				continue
			}
		case "unavailable", "failed":
			if snap.Blacklisted || !snap.InitialCheckDone || snap.Available {
				continue
			}
		case "blacklisted":
			if !snap.Blacklisted {
				continue
			}
		case "unchecked":
			if snap.InitialCheckDone {
				continue
			}
		}
		switch latency {
		case "", "all":
		case "tested":
			if snap.LastLatencyMs < 0 {
				continue
			}
		case "untested":
			if snap.LastLatencyMs >= 0 {
				continue
			}
		case "fast":
			if snap.LastLatencyMs < 0 || snap.LastLatencyMs > 800 {
				continue
			}
		case "slow":
			if snap.LastLatencyMs < 800 {
				continue
			}
		}
		if search != "" {
			localNames := ""
			for _, source := range snap.LocalSources {
				localNames += " " + source.Name
			}
			haystack := strings.ToLower(snap.Name + " " + snap.Tag + " " + snap.URI + " " + snap.Country + " " + snap.Region + " " + snap.Source + " " + snap.SubscriptionName + localNames)
			if !strings.Contains(haystack, search) {
				continue
			}
		}
		filtered = append(filtered, snap)
	}
	return filtered
}

func nodeListAvailability(q url.Values) string {
	availability := strings.ToLower(strings.TrimSpace(q.Get("availability")))
	if availability != "" {
		return availability
	}
	if available, ok := parseOptionalBoolParam(q, "available"); ok {
		if strings.TrimSpace(q.Get("available")) == "" {
			return ""
		}
		if available {
			return "available"
		}
		return "unavailable"
	}
	return ""
}

func nodeListSearch(q url.Values) string {
	for _, key := range []string{"q", "search", "keyword"} {
		if value := strings.ToLower(strings.TrimSpace(q.Get(key))); value != "" {
			return value
		}
	}
	return ""
}

func sortNodeSnapshots(nodes []Snapshot, sortBy string) {
	sortBy = strings.ToLower(strings.TrimSpace(sortBy))
	sort.SliceStable(nodes, func(i, j int) bool {
		a, b := nodes[i], nodes[j]
		switch sortBy {
		case "name":
			return a.Name < b.Name
		case "region":
			if a.Region == b.Region {
				return a.Name < b.Name
			}
			return a.Region < b.Region
		case "source":
			if a.Source == b.Source {
				return a.Name < b.Name
			}
			return a.Source < b.Source
		case "latency_desc":
			if a.LastLatencyMs == b.LastLatencyMs {
				return stableNodeSnapshotLess(a, b)
			}
			return a.LastLatencyMs > b.LastLatencyMs
		case "latency":
			if a.LastLatencyMs == b.LastLatencyMs {
				return stableNodeSnapshotLess(a, b)
			}
			if a.LastLatencyMs < 0 {
				return false
			}
			if b.LastLatencyMs < 0 {
				return true
			}
			return a.LastLatencyMs < b.LastLatencyMs
		default:
			return stableNodeSnapshotLess(a, b)
		}
	})
}

func stableNodeSnapshotLess(a, b Snapshot) bool {
	if a.Port != b.Port {
		return a.Port < b.Port
	}
	if a.Tag != b.Tag {
		return a.Tag < b.Tag
	}
	return a.Name < b.Name
}

func (s *Server) handleDebug(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	snapshots := s.mgr.Snapshot()
	var totalCalls, totalSuccess int64
	summaryOnly, ok := parseOptionalBoolParam(r.URL.Query(), "summary_only")
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid summary_only", "code": "invalid_bool"})
		return
	}
	debugNodes := make([]map[string]any, 0, len(snapshots))
	byProtocol := map[string]map[string]int{}
	for _, snap := range snapshots {
		totalCalls += snap.SuccessCount + int64(snap.FailureCount)
		totalSuccess += snap.SuccessCount
		proto := strings.TrimSpace(snap.Protocol)
		if proto == "" {
			proto = "unknown"
		}
		if byProtocol[proto] == nil {
			byProtocol[proto] = map[string]int{"total": 0, "available": 0, "blacklisted": 0, "dial_fail": 0, "http_fail": 0}
		}
		byProtocol[proto]["total"]++
		if snap.Blacklisted {
			byProtocol[proto]["blacklisted"]++
		} else if snap.Available {
			byProtocol[proto]["available"]++
		}
		switch snap.LastErrorStage {
		case ProbeStageDial:
			byProtocol[proto]["dial_fail"]++
		case ProbeStageHTTP:
			byProtocol[proto]["http_fail"]++
		}
		if summaryOnly {
			continue
		}
		debugNodes = append(debugNodes, map[string]any{
			"tag":                snap.Tag,
			"name":               snap.Name,
			"mode":               snap.Mode,
			"port":               snap.Port,
			"source":             snap.Source,
			"protocol":           snap.Protocol,
			"via_upstream":       snap.ViaUpstream,
			"failure_count":      snap.FailureCount,
			"success_count":      snap.SuccessCount,
			"active_connections": snap.ActiveConnections,
			"last_latency_ms":    snap.LastLatencyMs,
			"last_dial_ms":       snap.LastDialMs,
			"last_http_ms":       snap.LastHTTPMs,
			"last_success":       snap.LastSuccess,
			"last_failure":       snap.LastFailure,
			"last_error":         snap.LastError,
			"last_error_stage":   snap.LastErrorStage,
			"quarantine_reason":  snap.QuarantineReason,
			"available":          snap.Available,
			"blacklisted":        snap.Blacklisted,
			"timeline":           snap.Timeline,
		})
	}
	var successRate float64
	if totalCalls > 0 {
		successRate = float64(totalSuccess) / float64(totalCalls) * 100
	}
	// Governance effective-pool metrics (exclude structural quarantine from denominator).
	gHits := map[string]int{}
	effectiveTotal, effectiveOK := 0, 0
	for _, snap := range snapshots {
		if snap.QuarantineReason != "" {
			gHits[snap.QuarantineReason]++
			// strip host detail for rollup keys
			if i := strings.Index(snap.QuarantineReason, ":"); i > 0 {
				base := snap.QuarantineReason[:i]
				gHits[base]++
			}
			continue
		}
		effectiveTotal++
		if snap.Available && !snap.Blacklisted {
			effectiveOK++
		}
	}
	var effectiveRate float64
	if effectiveTotal > 0 {
		effectiveRate = float64(effectiveOK) / float64(effectiveTotal) * 100
	}
	resp := map[string]any{
		"node_count":    len(snapshots),
		"total_calls":   totalCalls,
		"total_success": totalSuccess,
		"success_rate":  successRate,
		"by_protocol":   byProtocol,
		"governance": map[string]any{
			"effective_total":   effectiveTotal,
			"effective_ok":      effectiveOK,
			"effective_rate":    effectiveRate,
			"quarantine_hits":   gHits,
			"quarantined_total": len(snapshots) - effectiveTotal,
		},
		"upstream_health": s.upstreamHealthSnapshot(),
	}
	if !summaryOnly {
		resp["nodes"] = debugNodes
	}
	writeJSON(w, resp)
}

func (s *Server) handleNodeAction(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/nodes/"), "/")
	if len(parts) < 1 {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "节点名称无效", "code": "invalid_node_name"})
		return
	}
	tag := parts[0]
	if tag == "" {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "节点名称无效", "code": "invalid_node_name"})
		return
	}
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}
	switch action {
	case "probe":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		latency, err := s.mgr.Probe(ctx, tag)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			writeJSON(w, map[string]any{"error": err.Error(), "code": "probe_failed"})
			return
		}
		latencyMs := latency.Milliseconds()
		if latencyMs == 0 && latency > 0 {
			latencyMs = 1 // Round up sub-millisecond latencies to 1ms
		}
		writeJSON(w, map[string]any{"message": "探测成功", "latency_ms": latencyMs})
	case "release":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
			return
		}
		if err := s.mgr.Release(tag); err != nil {
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]any{"error": err.Error(), "code": "node_not_found"})
			return
		}
		writeJSON(w, map[string]any{"message": "已解除拉黑"})
	case "blacklist":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
			return
		}
		var req struct {
			Duration string `json:"duration"` // e.g. "1h", "24h", "30m"
		}
		if r.Body != nil && r.Body != http.NoBody {
			if err := decodeSingleJSONBody(r, &req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "请求格式错误", "code": "invalid_request"})
				return
			}
		}
		if strings.TrimSpace(req.Duration) == "" {
			req.Duration = "24h"
		}
		duration, err := time.ParseDuration(req.Duration)
		if err != nil || duration <= 0 {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": fmt.Sprintf("无效的拉黑时长: %s", req.Duration), "code": "invalid_blacklist_duration"})
			return
		}
		if err := s.mgr.ManualBlacklist(tag, duration); err != nil {
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]any{"error": err.Error(), "code": "node_not_found"})
			return
		}
		writeJSON(w, map[string]any{"message": fmt.Sprintf("已拉黑 %s", duration)})
	case "region":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
			return
		}
		var req struct {
			Region string `json:"region"`
		}
		if err := decodeSingleJSONBody(r, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "请求格式错误", "code": "invalid_request"})
			return
		}
		region := strings.ToLower(strings.TrimSpace(req.Region))
		if !isAllowedManualRegion(region) {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "无效的地区", "code": "invalid_region"})
			return
		}
		if err := s.mgr.UpdateRegion(tag, region, ""); err != nil {
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]any{"error": err.Error(), "code": "node_not_found"})
			return
		}
		snap, err := s.mgr.SnapshotFor(tag)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]any{"error": err.Error(), "code": "node_not_found"})
			return
		}
		needReload := false
		s.cfgMu.Lock()
		if s.cfgSrc != nil && strings.TrimSpace(snap.URI) != "" {
			s.cfgSrc.SetRegionOverride(snap.URI, region)
			if err := s.cfgSrc.SaveSettings(); err != nil {
				s.cfgMu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
				writeJSON(w, map[string]any{"error": fmt.Sprintf("保存配置失败: %v", err), "code": "save_region_override_failed"})
				return
			}
			needReload = true
		}
		s.cfgMu.Unlock()
		writeJSON(w, map[string]any{
			"message":     "地区已确认，重载后将进入对应地区池",
			"need_reload": needReload,
			"node":        snap,
		})
	default:
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, map[string]any{"error": "unknown node action", "code": "unknown_node_action"})
	}
}

// handleProbeAll probes all nodes in batches and returns results via SSE
func (s *Server) handleProbeAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}

	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]any{"error": "SSE not supported", "code": "sse_not_supported"})
		return
	}

	// Get all nodes
	snapshots := s.mgr.Snapshot()
	total := len(snapshots)
	if total == 0 {
		emptyData, _ := json.Marshal(map[string]any{"type": "complete", "total": 0, "success": 0, "failed": 0})
		fmt.Fprintf(w, "data: %s\n\n", emptyData)
		flusher.Flush()
		return
	}

	// Send start event
	startData, _ := json.Marshal(map[string]any{"type": "start", "total": total})
	fmt.Fprintf(w, "data: %s\n\n", startData)
	flusher.Flush()

	// Create context with timeout
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	// Probe all nodes with semaphore control
	type probeResult struct {
		tag     string
		name    string
		latency int64
		err     string
	}
	results := make(chan probeResult, total)
	var wg sync.WaitGroup

	// Launch probes with semaphore control
	for _, snap := range snapshots {
		wg.Add(1)
		go func(snap Snapshot) {
			defer wg.Done()

			// Acquire semaphore permit
			if err := s.probeSem.Acquire(ctx, 1); err != nil {
				results <- probeResult{
					tag:  snap.Tag,
					name: snap.Name,
					err:  "probe cancelled: " + err.Error(),
				}
				return
			}
			defer s.probeSem.Release(1)

			// Execute probe
			probeCtx, probeCancel := context.WithTimeout(ctx, 10*time.Second)
			defer probeCancel()

			latency, err := s.mgr.Probe(probeCtx, snap.Tag)
			if err != nil {
				results <- probeResult{
					tag:     snap.Tag,
					name:    snap.Name,
					latency: -1,
					err:     err.Error(),
				}
			} else {
				results <- probeResult{
					tag:     snap.Tag,
					name:    snap.Name,
					latency: latency.Milliseconds(),
					err:     "",
				}
			}
		}(snap)
	}

	// Wait for all probes to complete
	go func() {
		wg.Wait()
		close(results)
	}()

	// Collect results
	successCount := 0
	failedCount := 0
	count := 0

	for result := range results {
		count++
		if result.err != "" {
			failedCount++
		} else {
			successCount++
		}

		status := "success"
		if result.err != "" {
			status = "error"
		}

		eventPayload := map[string]any{
			"type":     "progress",
			"tag":      result.tag,
			"name":     result.name,
			"latency":  result.latency,
			"status":   status,
			"error":    result.err,
			"current":  count,
			"total":    total,
			"progress": float64(count) / float64(total) * 100,
		}
		eventData, _ := json.Marshal(eventPayload)
		fmt.Fprintf(w, "data: %s\n\n", eventData)
		flusher.Flush()
	}

	// Send complete event
	completeData, _ := json.Marshal(map[string]any{"type": "complete", "total": total, "success": successCount, "failed": failedCount})
	fmt.Fprintf(w, "data: %s\n\n", completeData)
	flusher.Flush()
}

func writeJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func decodeSingleJSONBody(r *http.Request, v any) error {
	return decodeSingleJSONReader(r.Body, v)
}

func decodeSingleJSONBytes(data []byte, v any) error {
	return decodeSingleJSONReader(bytes.NewReader(data), v)
}

func decodeSingleJSONReader(reader io.Reader, v any) error {
	decoder := json.NewDecoder(reader)
	if err := decoder.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("request body must contain a single JSON value")
		}
		return err
	}
	return nil
}

// authPrincipal is the authenticated caller for a request.
type authPrincipal struct {
	Role string // read | admin
	Via  string // api_key | session | open
	Name string // api key name when Via=api_key
}

type authContextKey struct{}

func principalFromRequest(r *http.Request) (authPrincipal, bool) {
	if r == nil {
		return authPrincipal{}, false
	}
	p, ok := r.Context().Value(authContextKey{}).(authPrincipal)
	return p, ok
}

func withPrincipal(r *http.Request, p authPrincipal) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), authContextKey{}, p))
}

func roleAtLeast(have, need string) bool {
	if need == "read" {
		return have == "read" || have == "admin"
	}
	return have == "admin"
}

// authenticate resolves the caller. When enabled API keys exist, anonymous open
// mode is disabled even if management.password is empty.
func (s *Server) authenticate(r *http.Request) (authPrincipal, bool) {
	s.cfgMu.RLock()
	password := s.cfg.Password
	keys := config.ManagementConfig{APIKeys: s.cfg.APIKeys}.EnabledAPIKeys()
	s.cfgMu.RUnlock()

	// 1) X-API-Key — explicit machine credential
	if apiKey := strings.TrimSpace(r.Header.Get("X-API-Key")); apiKey != "" {
		if p, ok := matchAPIKey(keys, apiKey); ok {
			return p, true
		}
		// Only hard-fail when API keys are configured. Otherwise ignore a
		// stale/bogus header so open mode and session cookies still work.
		if len(keys) > 0 {
			return authPrincipal{}, false
		}
	}

	// 2) Authorization: Bearer <api_key|session>
	if authHeader := r.Header.Get("Authorization"); authHeader != "" {
		token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		if token != "" && !strings.EqualFold(token, authHeader) {
			if p, ok := matchAPIKey(keys, token); ok {
				return p, true
			}
			if s.validateSession(token) {
				return authPrincipal{Role: "admin", Via: "session"}, true
			}
			// Invalid bearer: fall through to cookie. A proxy may inject a stale
			// Authorization header while the WebUI session cookie is still valid.
		}
	}

	// 3) session cookie (WebUI)
	if cookie, err := r.Cookie("session_token"); err == nil && s.validateSession(cookie.Value) {
		return authPrincipal{Role: "admin", Via: "session"}, true
	}

	// 4) open mode only when no password and no enabled API keys
	if password == "" && len(keys) == 0 {
		return authPrincipal{Role: "admin", Via: "open"}, true
	}
	return authPrincipal{}, false
}

func matchAPIKey(keys []config.APIKeyConfig, provided string) (authPrincipal, bool) {
	provided = strings.TrimSpace(provided)
	if provided == "" {
		return authPrincipal{}, false
	}
	for _, k := range keys {
		if !secureCompareStrings(k.Key, provided) {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(k.Role))
		if role != "admin" {
			role = "read"
		}
		return authPrincipal{Role: role, Via: "api_key", Name: k.Name}, true
	}
	return authPrincipal{}, false
}

// withAuth is an alias for admin-level access (WebUI / full management).
func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return s.withRole("admin", next)
}

// withRole requires authentication and a minimum role (read or admin).
func (s *Server) withRole(need string, next http.HandlerFunc) http.HandlerFunc {
	need = strings.ToLower(strings.TrimSpace(need))
	if need != "admin" {
		need = "read"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.authenticate(r)
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			writeJSON(w, map[string]any{"error": "未授权，请先登录", "code": "unauthorized"})
			return
		}
		if !roleAtLeast(p.Role, need) {
			w.WriteHeader(http.StatusForbidden)
			writeJSON(w, map[string]any{"error": "权限不足", "code": "forbidden"})
			return
		}
		next(w, withPrincipal(r, p))
	}
}

// withCORS adds optional CORS headers when management.cors_origins is set.
func (s *Server) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.cfgMu.RLock()
		origins := append([]string(nil), s.cfg.CORSOrigins...)
		s.cfgMu.RUnlock()

		if len(origins) > 0 {
			origin := strings.TrimSpace(r.Header.Get("Origin"))
			if origin != "" && corsOriginAllowed(origins, origin) {
				// Always echo the request Origin (never literal "*") so
				// Access-Control-Allow-Credentials: true is browser-legal.
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, X-API-Key, Content-Type")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func corsOriginAllowed(allowed []string, origin string) bool {
	for _, o := range allowed {
		if o == "*" || o == origin {
			return true
		}
	}
	return false
}

// requireAdmin rejects non-admin principals. Used inside mixed GET/write handlers
// that are registered at read scope so GET stays readable.
func requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	p, ok := principalFromRequest(r)
	if ok && roleAtLeast(p.Role, "admin") {
		return true
	}
	w.WriteHeader(http.StatusForbidden)
	writeJSON(w, map[string]any{"error": "权限不足", "code": "forbidden"})
	return false
}

// handleAuthStatus reports whether the current browser already has a valid
// session. It intentionally returns 200 for anonymous users so the SPA can
// decide whether to show the login screen without generating noisy 401 console
// errors from protected endpoints during first paint.
func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	s.cfgMu.RLock()
	password := s.cfg.Password
	hasKeys := len(config.ManagementConfig{APIKeys: s.cfg.APIKeys}.EnabledAPIKeys()) > 0
	s.cfgMu.RUnlock()
	if password == "" && !hasKeys {
		writeJSON(w, map[string]any{
			"authenticated":     true,
			"password_required": false,
			"no_password":       true,
			"api_keys_required": false,
		})
		return
	}
	p, ok := s.authenticate(r)
	writeJSON(w, map[string]any{
		"authenticated":     ok,
		"password_required": password != "",
		"api_keys_required": hasKeys && password == "",
		"role":              p.Role,
		"via":               p.Via,
	})
}

// handleAuth 处理登录认证
func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}

	s.cfgMu.RLock()
	password := s.cfg.Password
	hasKeys := len(config.ManagementConfig{APIKeys: s.cfg.APIKeys}.EnabledAPIKeys()) > 0
	s.cfgMu.RUnlock()

	// No password configured.
	if password == "" {
		if hasKeys {
			// Config validation should prevent this; refuse rather than mint admin.
			w.WriteHeader(http.StatusServiceUnavailable)
			writeJSON(w, map[string]any{
				"error": "已配置 api_keys 但未设置 management.password，WebUI 无法登录；请设置密码或使用 API Key",
				"code":  "password_required_with_api_keys",
			})
			return
		}
		// Fully open management surface — no session needed.
		writeJSON(w, map[string]any{"message": "无需密码", "no_password": true})
		return
	}

	var req struct {
		Password string `json:"password"`
	}

	if err := decodeSingleJSONBody(r, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "请求格式错误", "code": "invalid_request"})
		return
	}

	// 使用 constant-time 比较防止时序攻击
	if !secureCompareStrings(req.Password, password) {
		// 添加随机延迟防止暴力破解
		time.Sleep(time.Duration(100+mathrand.Intn(200)) * time.Millisecond)
		w.WriteHeader(http.StatusUnauthorized)
		writeJSON(w, map[string]any{"error": "密码错误", "code": "invalid_password"})
		return
	}

	// 创建新会话
	session, err := s.createSession()
	if err != nil {
		s.logger.Printf("Failed to create session: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]any{"error": "服务器错误", "code": "session_create_failed"})
		return
	}

	// 设置 HttpOnly Cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "session_token",
		Value:    session.Token,
		Path:     "/",
		HttpOnly: true,
		Secure:   false, // 生产环境应启用 HTTPS 并设为 true
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(s.sessionTTL.Seconds()),
	})

	writeJSON(w, map[string]any{
		"message": "登录成功",
		"token":   session.Token,
	})
}

// handleExport 导出所有可用代理池节点的代理 URI，每行一个。
// query 参数:
//   - scheme=http   (默认)
//   - scheme=socks5
//   - scheme=all    (同时导出 HTTP 和 SOCKS5)
//
// 在 pool/hybrid 模式下，还会导出 Pool 代理池入口和 GeoIP 分区路由入口。
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}

	// Export always embeds live proxy credentials. Route is withRole(admin);
	// keep an in-handler guard for direct unit-test calls that inject a
	// non-admin principal. Missing principal (open/unit-test) is allowed.
	if p, ok := principalFromRequest(r); ok && !roleAtLeast(p.Role, "admin") {
		w.WriteHeader(http.StatusForbidden)
		writeJSON(w, map[string]any{"error": "权限不足，export 需 admin key 或 session", "code": "forbidden"})
		return
	}

	scheme := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scheme")))
	if scheme == "" {
		scheme = "http"
	}
	if scheme != "http" && scheme != "socks5" && scheme != "all" {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid scheme, use http/socks5/all", "code": "invalid_scheme"})
		return
	}

	// 只导出初始检查通过的可用节点。SnapshotFiltered(true) 会保留未检查节点，
	// 适合前端候选展示，但导出给用户使用时必须避免暴露尚未验证的端口。
	snapshots := s.mgr.Snapshot()
	var lines []string

	seen := make(map[string]bool)

	// 读取运行模式和监听配置
	s.cfgMu.RLock()
	mode := ""
	var listenerCfg config.ListenerConfig
	var geoipCfg config.GeoIPConfig
	if s.cfgSrc != nil {
		mode = s.cfgSrc.Mode
		listenerCfg = s.cfgSrc.Listener
		geoipCfg = s.cfgSrc.GeoIP
	}
	s.cfgMu.RUnlock()

	// Pool 代理池入口（pool 或 hybrid 模式）
	if (mode == "pool" || mode == "hybrid") && listenerCfg.Port > 0 {
		poolAddr := listenerCfg.Address
		if poolAddr == "" || poolAddr == "0.0.0.0" || poolAddr == "::" {
			if extIP, _, _, _ := s.getSettings(); extIP != "" {
				poolAddr = extIP
			}
		}
		var poolAuth string
		if listenerCfg.Username != "" && listenerCfg.Password != "" {
			poolAuth = fmt.Sprintf("%s:%s@", listenerCfg.Username, listenerCfg.Password)
		}
		lines = append(lines, "# Pool 代理池入口")
		poolHTTP := fmt.Sprintf("http://%s%s:%d", poolAuth, poolAddr, listenerCfg.Port)
		poolSocks := fmt.Sprintf("socks5://%s%s:%d", poolAuth, poolAddr, listenerCfg.Port)
		switch scheme {
		case "http":
			lines = append(lines, poolHTTP)
			seen[poolHTTP] = true
		case "socks5":
			lines = append(lines, poolSocks)
			seen[poolSocks] = true
		case "all":
			lines = append(lines, poolHTTP)
			seen[poolHTTP] = true
			lines = append(lines, poolSocks)
			seen[poolSocks] = true
		}
	}

	// GeoIP 分区路由入口。GeoIP router exposes HTTP only. Standard clients
	// select regions through username suffixes, so omit it from socks5-only
	// exports to keep the file scheme-homogeneous.
	if geoipCfg.Enabled && geoipCfg.Port > 0 && scheme != "socks5" {
		geoAddr := geoipCfg.Listen
		if geoAddr == "" || geoAddr == "0.0.0.0" || geoAddr == "::" {
			if extIP, _, _, _ := s.getSettings(); extIP != "" {
				geoAddr = extIP
			}
		}
		var geoAuth string
		if listenerCfg.Username != "" && listenerCfg.Password != "" {
			geoAuth = fmt.Sprintf("%s:%s@", listenerCfg.Username, listenerCfg.Password)
		}
		regions := geoip.AllRegions()
		var suffixParts []string
		for _, r := range regions {
			if r != "other" {
				suffixParts = append(suffixParts, fmt.Sprintf("%s-%s", listenerCfg.Username, r))
			}
		}
		if listenerCfg.Username != "" {
			lines = append(lines, fmt.Sprintf("# GeoIP 分区路由入口 (地区使用用户名后缀: %s)", strings.Join(suffixParts, " ")))
		} else {
			lines = append(lines, "# GeoIP 分区路由入口")
		}
		// GeoIP 路由仅支持 HTTP
		geoURI := fmt.Sprintf("http://%s%s:%d", geoAuth, geoAddr, geoipCfg.Port)
		if !seen[geoURI] {
			lines = append(lines, geoURI)
			seen[geoURI] = true
		}
	}

	// Multi-port 独立节点
	if len(snapshots) > 0 && (mode == "hybrid" || mode == "multi-port" || mode == "") {
		lines = append(lines, "# Multi-port 独立节点")
	}
	for _, snap := range snapshots {
		if !snap.InitialCheckDone || !snap.Available || snap.Blacklisted {
			continue
		}
		// 只导出有监听地址和端口的节点
		if snap.ListenAddress == "" || snap.Port == 0 {
			continue
		}

		listenAddr := snap.ListenAddress
		if listenAddr == "0.0.0.0" || listenAddr == "::" {
			if extIP, _, _, _ := s.getSettings(); extIP != "" {
				listenAddr = extIP
			}
		}

		var authPart string
		if s.cfg.ProxyUsername != "" && s.cfg.ProxyPassword != "" {
			authPart = fmt.Sprintf("%s:%s@", s.cfg.ProxyUsername, s.cfg.ProxyPassword)
		}
		httpURI := fmt.Sprintf("http://%s%s:%d", authPart, listenAddr, snap.Port)
		socksURI := fmt.Sprintf("socks5://%s%s:%d", authPart, listenAddr, snap.Port)

		switch scheme {
		case "http":
			if !seen[httpURI] {
				lines = append(lines, httpURI)
				seen[httpURI] = true
			}
		case "socks5":
			if !seen[socksURI] {
				lines = append(lines, socksURI)
				seen[socksURI] = true
			}
		case "all":
			if !seen[httpURI] {
				lines = append(lines, httpURI)
				seen[httpURI] = true
			}
			if !seen[socksURI] {
				lines = append(lines, socksURI)
				seen[socksURI] = true
			}
		}
	}

	// 返回纯文本，每行一个 URI
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	filename := "proxy_pool.txt"
	if scheme == "socks5" {
		filename = "proxy_pool_socks5.txt"
	} else if scheme == "all" {
		filename = "proxy_pool_all.txt"
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))
	_, _ = w.Write([]byte(strings.Join(lines, "\n")))
}

func (s *Server) handleCloudflareCache(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		items := s.currentCloudflareCacheList()
		if items == nil {
			items = []cloudflarecheck.Result{}
		}
		writeJSON(w, map[string]any{"data": items, "count": len(items)})
	case http.MethodPost, http.MethodDelete:
		if !requireAdmin(w, r) {
			return
		}
		s.cfChecker.ClearCache()
		writeJSON(w, map[string]any{"message": "cache cleared"})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
	}
}

func (s *Server) currentCloudflareCacheList() []cloudflarecheck.Result {
	if s == nil || s.cfChecker == nil {
		return nil
	}
	items := s.cfChecker.CacheList()
	if s.mgr == nil {
		return items
	}
	snapshots := s.mgr.Snapshot()
	currentByTag := make(map[string]Snapshot, len(snapshots))
	currentByPort := make(map[uint16]Snapshot, len(snapshots))
	for _, snap := range snapshots {
		if strings.TrimSpace(snap.Tag) != "" {
			currentByTag[snap.Tag] = snap
		}
		if snap.Port != 0 {
			currentByPort[snap.Port] = snap
		}
	}
	if len(currentByTag) == 0 && len(currentByPort) == 0 {
		return nil
	}
	out := make([]cloudflarecheck.Result, 0, len(items))
	for _, item := range items {
		var snap Snapshot
		ok := false
		if strings.TrimSpace(item.NodeTag) != "" {
			snap, ok = currentByTag[item.NodeTag]
		}
		if !ok && item.Port != 0 {
			snap, ok = currentByPort[item.Port]
		}
		if !ok {
			continue
		}
		if strings.TrimSpace(snap.Name) != "" {
			item.NodeName = snap.Name
		}
		if strings.TrimSpace(snap.Tag) != "" {
			item.NodeTag = snap.Tag
		}
		if strings.TrimSpace(snap.Region) != "" {
			item.Region = strings.ToLower(strings.TrimSpace(snap.Region))
		}
		if strings.TrimSpace(snap.ListenAddress) != "" {
			item.Host = snap.ListenAddress
		}
		if snap.Port != 0 {
			item.Port = snap.Port
		}
		out = append(out, item)
	}
	return out
}

func (s *Server) handleCloudflareCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	region := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("region")))
	if region == "" {
		region = "all"
	}
	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	if mode == "" {
		mode = "multi-port"
	}
	source := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))
	count := 10
	if raw := strings.TrimSpace(r.URL.Query().Get("count")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "invalid count", "code": "invalid_count"})
			return
		}
		count = parsed
	}
	includeUnavailable, ok := parseOptionalBoolParam(r.URL.Query(), "include_unavailable")
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid include_unavailable", "code": "invalid_bool"})
		return
	}
	scopeAll, ok := parseOptionalScopeAllParam(r.URL.Query())
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid scope", "code": "invalid_scope"})
		return
	}
	includeUnavailable = includeUnavailable || scopeAll
	retryFailed, ok := parseOptionalBoolParam(r.URL.Query(), "retry_failed")
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid retry_failed", "code": "invalid_bool"})
		return
	}
	if !isAllowedMonitorRegion(region) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid region", "code": "invalid_region"})
		return
	}
	if code, ok := normalizeQualityJobSource(&source); !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": strings.ReplaceAll(code, "_", " "), "code": code})
		return
	}
	if !isAllowedMonitorMode(mode) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "only multi-port mode is supported in cloudflare check", "code": "invalid_mode"})
		return
	}
	if startBackground := s.startBackgroundQualityCheck(w, r, quality.CheckCloudflare, region, mode, source, count, includeUnavailable, retryFailed); startBackground {
		return
	}
	const maxSyncCloudflareCount = 50
	if count > maxSyncCloudflareCount {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{
			"error":     fmt.Sprintf("cloudflare sync count is limited to %d; use background=true for larger scans", maxSyncCloudflareCount),
			"code":      "use_background",
			"max_count": maxSyncCloudflareCount,
		})
		return
	}
	maxCount := 50
	if includeUnavailable {
		maxCount = 500
	}
	if count > maxCount {
		count = maxCount
	}
	var retryTags map[string]bool
	if retryFailed {
		retryTags = failedCloudflareTags(s.cfChecker.CacheList())
		if len(retryTags) == 0 {
			writeJSON(w, map[string]any{
				"region":              region,
				"mode":                "multi-port",
				"requested_count":     count,
				"checked_count":       0,
				"retry_failed":        true,
				"include_unavailable": includeUnavailable,
				"summary":             summarizeCloudflare(nil),
				"data":                []cloudflarecheck.Result{},
			})
			return
		}
	}
	targets, err := s.buildCloudflareTargets(region, source, count, includeUnavailable, retryTags)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": err.Error(), "code": "no_targets"})
		return
	}
	if retryFailed {
		for _, target := range targets {
			key := target.NodeTag
			if key == "" {
				key = fmt.Sprintf("%s:%d", target.Host, target.Port)
			}
			s.cfChecker.DeleteCache(key)
		}
	}
	results := s.cfChecker.CheckTargets(r.Context(), targets)
	writeJSON(w, map[string]any{
		"region":              region,
		"mode":                "multi-port",
		"requested_count":     count,
		"checked_count":       len(results),
		"retry_failed":        retryFailed,
		"include_unavailable": includeUnavailable,
		"summary":             summarizeCloudflare(results),
		"data":                results,
		"note":                "local Cloudflare compatibility score, not Cloudflare Enterprise Bot Score",
	})
}

func (s *Server) buildCloudflareTargets(region, source string, count int, includeUnavailable bool, targetTags map[string]bool) ([]cloudflarecheck.ProxyTarget, error) {
	s.cfgMu.RLock()
	username := s.cfg.ProxyUsername
	password := s.cfg.ProxyPassword
	s.cfgMu.RUnlock()

	snaps := s.mgr.SnapshotFiltered(!includeUnavailable)
	targets := make([]cloudflarecheck.ProxyTarget, 0, count)
	source = strings.ToLower(strings.TrimSpace(source))
	for _, snap := range snaps {
		if snap.ListenAddress == "" || snap.Port == 0 {
			continue
		}
		if !includeUnavailable && (!snap.InitialCheckDone || !snap.Available || snap.Blacklisted) {
			continue
		}
		if region != "all" && !extractorSnapshotMatchesRegion(snap, region) {
			continue
		}
		snapSource := strings.ToLower(strings.TrimSpace(snap.Source))
		if snapSource == "" {
			snapSource = "unknown"
		}
		if source != "" && source != "all" && snapSource != source {
			continue
		}
		if targetTags != nil && !targetTags[snap.Tag] {
			continue
		}
		host := s.resolveLocalHost(snap.ListenAddress)
		auth := ""
		if username != "" || password != "" {
			auth = url.UserPassword(username, password).String() + "@"
		}
		targets = append(targets, cloudflarecheck.ProxyTarget{
			NodeName: snap.Name,
			NodeTag:  snap.Tag,
			Region:   extractorBestRegion(snap),
			Host:     host,
			Port:     snap.Port,
			ProxyURL: fmt.Sprintf("http://%s%s:%d", auth, host, snap.Port),
		})
		if len(targets) >= count {
			break
		}
	}
	if len(targets) == 0 {
		return nil, errors.New("没有可用于 CF 评分的 multi-port 节点")
	}
	return targets, nil
}

func failedCloudflareTags(results []cloudflarecheck.Result) map[string]bool {
	failed := make(map[string]bool)
	for _, result := range results {
		if result.NodeTag != "" && (result.Level == "failed" || result.Error != "") {
			failed[result.NodeTag] = true
		}
	}
	return failed
}

func failedReputationTags(results []reputation.NodeResult) map[string]bool {
	failed := make(map[string]bool)
	for _, result := range results {
		if result.Error == "" && (result.Result == nil || result.Result.Error == "") {
			continue
		}
		key := monitorTargetKey(result.NodeTag, result.Host, result.Port)
		if key != "" {
			failed[key] = true
		}
	}
	return failed
}

func monitorTargetKey(tag, host string, port uint16) string {
	if tag != "" {
		return tag
	}
	if host == "" || port == 0 {
		return ""
	}
	return fmt.Sprintf("%s:%d", host, port)
}

func summarizeCloudflare(results []cloudflarecheck.Result) map[string]int {
	summary := map[string]int{"excellent": 0, "good": 0, "fair": 0, "poor": 0, "failed": 0}
	for _, result := range results {
		if result.Level == "failed" || (result.Error != "" && !result.HTTP204OK && !result.TraceOK) {
			summary["failed"]++
			continue
		}
		if _, ok := summary[result.Level]; ok {
			summary[result.Level]++
		}
	}
	return summary
}

func isAllowedMonitorRegion(region string) bool {
	if region == "all" {
		return true
	}
	for _, known := range geoip.AllRegions() {
		if region == known {
			return true
		}
	}
	return false
}

func isAllowedManualRegion(region string) bool {
	if region == geoip.RegionOther || region == "all" {
		return false
	}
	for _, known := range geoip.AllRegions() {
		if region == known {
			return true
		}
	}
	return false
}

func isAllowedMonitorMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "multi-port", "multi_port", "multi":
		return true
	default:
		return false
	}
}

func (s *Server) handleReputationIP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	ip := strings.TrimSpace(r.URL.Query().Get("ip"))
	if ip == "" {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "missing ip", "code": "missing_ip"})
		return
	}
	result, err := s.repChecker.LookupIP(r.Context(), ip)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": err.Error(), "code": "lookup_failed"})
		return
	}
	writeJSON(w, map[string]any{"data": result})
}

func (s *Server) handleReputationCache(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		items := s.repChecker.CacheList()
		if items == nil {
			items = []reputation.Result{}
		}
		writeJSON(w, map[string]any{"data": items, "count": len(items)})
	case http.MethodDelete, http.MethodPost:
		if !requireAdmin(w, r) {
			return
		}
		s.repChecker.ClearCache()
		writeJSON(w, map[string]any{"message": "cache cleared"})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
	}
}

func (s *Server) handleReputationCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	region := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("region")))
	if region == "" {
		region = "all"
	}
	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	if mode == "" {
		mode = "multi-port"
	}
	source := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))
	count := 10
	if raw := strings.TrimSpace(r.URL.Query().Get("count")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "invalid count", "code": "invalid_count"})
			return
		}
		count = parsed
	}
	retryFailed, ok := parseOptionalBoolParam(r.URL.Query(), "retry_failed")
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid retry_failed", "code": "invalid_bool"})
		return
	}
	if !isAllowedMonitorRegion(region) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid region", "code": "invalid_region"})
		return
	}
	if code, ok := normalizeQualityJobSource(&source); !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": strings.ReplaceAll(code, "_", " "), "code": code})
		return
	}
	includeUnavailable, ok := parseOptionalBoolParam(r.URL.Query(), "include_unavailable")
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid include_unavailable", "code": "invalid_bool"})
		return
	}
	scopeAll, ok := parseOptionalScopeAllParam(r.URL.Query())
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid scope", "code": "invalid_scope"})
		return
	}
	includeUnavailable = includeUnavailable || scopeAll
	updateRegions, ok := parseOptionalBoolParam(r.URL.Query(), "update_regions")
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid update_regions", "code": "invalid_bool"})
		return
	}
	if !isAllowedMonitorMode(mode) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "only multi-port mode is supported in reputation check", "code": "invalid_mode"})
		return
	}
	if startBackground := s.startBackgroundQualityCheck(w, r, quality.CheckReputation, region, mode, source, count, includeUnavailable, retryFailed); startBackground {
		return
	}
	const maxSyncReputationCount = 5
	if count > maxSyncReputationCount {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{
			"error":     fmt.Sprintf("reputation sync count is limited to %d; use background=true for larger scans", maxSyncReputationCount),
			"code":      "use_background",
			"max_count": maxSyncReputationCount,
		})
		return
	}
	maxCount := 50
	if retryFailed || scopeAll || includeUnavailable {
		maxCount = 500
	}
	if count > maxCount {
		count = maxCount
	}
	var retryTags map[string]bool
	if retryFailed {
		retryTags = failedReputationTags(s.repChecker.NodeResults())
		if len(retryTags) == 0 {
			writeJSON(w, map[string]any{
				"region":              region,
				"mode":                "multi-port",
				"requested_count":     count,
				"checked_count":       0,
				"retry_failed":        true,
				"include_unavailable": includeUnavailable,
				"summary":             summarizeReputation(nil),
				"data":                []reputation.NodeResult{},
			})
			return
		}
	}

	targets, err := s.buildReputationTargets(region, source, count, includeUnavailable, retryTags)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": err.Error(), "code": "no_targets"})
		return
	}
	results := s.repChecker.CheckProxies(r.Context(), targets, reputationExpectedCountry(region))
	summary := summarizeReputation(results)
	resp := map[string]any{
		"region":              region,
		"mode":                "multi-port",
		"requested_count":     count,
		"checked_count":       len(results),
		"retry_failed":        retryFailed,
		"include_unavailable": includeUnavailable,
		"summary":             summary,
		"data":                results,
	}
	if updateRegions {
		resp["region_updates"] = s.applyReputationRegionResults(results)
	}
	writeJSON(w, resp)
}

type reputationRegionUpdateSummary struct {
	Checked    int      `json:"checked"`
	Updated    int      `json:"updated"`
	Unchanged  int      `json:"unchanged"`
	Skipped    int      `json:"skipped"`
	Persisted  int      `json:"persisted"`
	NeedReload bool     `json:"need_reload"`
	Errors     []string `json:"errors,omitempty"`
}

func (s *Server) applyReputationRegionResults(results []reputation.NodeResult) reputationRegionUpdateSummary {
	summary := reputationRegionUpdateSummary{Checked: len(results)}
	if s == nil || s.mgr == nil {
		summary.Skipped = len(results)
		return summary
	}
	for _, item := range results {
		if item.Error != "" || item.Result == nil || strings.TrimSpace(item.Result.Error) != "" {
			summary.Skipped++
			continue
		}
		region := strings.ToLower(strings.TrimSpace(item.Result.CountryCode))
		if !geoip.IsRegionCode(region) {
			summary.Skipped++
			continue
		}
		tag := strings.TrimSpace(item.NodeTag)
		if tag == "" {
			summary.Skipped++
			continue
		}
		snap, err := s.mgr.SnapshotFor(tag)
		if err != nil {
			summary.Skipped++
			summary.Errors = append(summary.Errors, err.Error())
			continue
		}
		if strings.EqualFold(strings.TrimSpace(snap.Region), region) {
			summary.Unchanged++
			continue
		}
		country := geoip.RegionName(region)
		if err := s.mgr.UpdateRegion(tag, region, country); err != nil {
			summary.Skipped++
			summary.Errors = append(summary.Errors, err.Error())
			continue
		}
		summary.Updated++
		if s.persistRegionOverrideFromReputation(snap.URI, region) {
			summary.Persisted++
			summary.NeedReload = true
		}
	}
	return summary
}

func (s *Server) persistRegionOverrideFromReputation(uri, region string) bool {
	if s == nil || strings.TrimSpace(uri) == "" || strings.TrimSpace(region) == "" {
		return false
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if s.cfgSrc == nil {
		return false
	}
	s.cfgSrc.SetRegionOverride(uri, region)
	if err := s.cfgSrc.SaveSettings(); err != nil {
		if s.logger != nil {
			s.logger.Printf("save reputation region override failed: %v", err)
		}
		return false
	}
	return true
}

func (s *Server) buildReputationTargets(region, source string, count int, includeUnavailable bool, targetTags map[string]bool) ([]reputation.ProxyTarget, error) {
	s.cfgMu.RLock()
	username := s.cfg.ProxyUsername
	password := s.cfg.ProxyPassword
	s.cfgMu.RUnlock()

	snaps := s.mgr.SnapshotFiltered(!includeUnavailable)
	targets := make([]reputation.ProxyTarget, 0, count)
	source = strings.ToLower(strings.TrimSpace(source))
	for _, snap := range snaps {
		if snap.ListenAddress == "" || snap.Port == 0 {
			continue
		}
		if !includeUnavailable && (!snap.InitialCheckDone || !snap.Available || snap.Blacklisted) {
			continue
		}
		if region != "all" && !extractorSnapshotMatchesRegion(snap, region) {
			continue
		}
		snapSource := strings.ToLower(strings.TrimSpace(snap.Source))
		if snapSource == "" {
			snapSource = "unknown"
		}
		if source != "" && source != "all" && snapSource != source {
			continue
		}
		host := s.resolveLocalHost(snap.ListenAddress)
		if targetTags != nil && !targetTags[monitorTargetKey(snap.Tag, host, snap.Port)] {
			continue
		}
		auth := ""
		if username != "" || password != "" {
			auth = url.UserPassword(username, password).String() + "@"
		}
		proxyURL := fmt.Sprintf("http://%s%s:%d", auth, host, snap.Port)
		targets = append(targets, reputation.ProxyTarget{
			NodeName: snap.Name,
			NodeTag:  snap.Tag,
			Region:   extractorBestRegion(snap),
			Host:     host,
			Port:     snap.Port,
			Mode:     "multi-port",
			ProxyURL: proxyURL,
		})
		if len(targets) >= count {
			break
		}
	}
	if len(targets) == 0 {
		return nil, errors.New("没有可用于信誉检查的 multi-port 节点")
	}
	return targets, nil
}

func reputationExpectedCountry(region string) string {
	if geoip.IsRegionCode(region) {
		return strings.ToUpper(region)
	}
	return ""
}

func summarizeReputation(results []reputation.NodeResult) map[string]int {
	summary := map[string]int{"low": 0, "medium": 0, "high": 0, "failed": 0}
	for _, item := range results {
		if item.Error != "" || item.Result == nil {
			summary["failed"]++
			continue
		}
		summary[item.Result.RiskLevel]++
	}
	return summary
}

type extractorProxyEntry struct {
	Host       string `json:"host"`
	Port       uint16 `json:"port"`
	Username   string `json:"username,omitempty"`
	Password   string `json:"password,omitempty"`
	Path       string `json:"path,omitempty"`
	Region     string `json:"region,omitempty"`
	Mode       string `json:"mode,omitempty"`
	Remark     string `json:"remark,omitempty"`
	RefreshURL string `json:"refresh_url,omitempty"`
	NodeName   string `json:"node_name,omitempty"`
	NodeTag    string `json:"node_tag,omitempty"`
}

func androidExtractorRegions() []string {
	return androidports.RegionOrder()
}

func androidExtractorPort(cfg config.AndroidProxyConfig, usedPorts []uint16, region string) uint16 {
	return androidports.PortForAvoiding(cfg, usedPorts, region)
}

func (s *Server) handleExtractor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}

	region := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("region")))
	if region == "" {
		region = "all"
	}
	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	if mode == "" {
		s.cfgMu.RLock()
		if s.cfgSrc != nil {
			mode = settingsCoreMode(s.cfgSrc.Mode)
		}
		s.cfgMu.RUnlock()
		if mode == "" {
			mode = "pool"
		}
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "http_url"
	}
	reveal, ok := parseOptionalBoolParam(r.URL.Query(), "reveal")
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid reveal", "code": "invalid_bool"})
		return
	}
	// Credential reveal is admin-only. Read keys always get masked entries.
	if reveal {
		if p, ok := principalFromRequest(r); !ok || !roleAtLeast(p.Role, "admin") {
			// Missing principal = open/unit-test path without middleware: allow reveal
			// only when management is fully open (no password, no keys).
			if ok {
				w.WriteHeader(http.StatusForbidden)
				writeJSON(w, map[string]any{"error": "reveal=true 需要 admin key 或 session", "code": "forbidden"})
				return
			}
			s.cfgMu.RLock()
			open := s.cfg.Password == "" && len(config.ManagementConfig{APIKeys: s.cfg.APIKeys}.EnabledAPIKeys()) == 0
			s.cfgMu.RUnlock()
			if !open {
				w.WriteHeader(http.StatusForbidden)
				writeJSON(w, map[string]any{"error": "reveal=true 需要 admin key 或 session", "code": "forbidden"})
				return
			}
		}
	}

	count := 1
	if rawCount := strings.TrimSpace(r.URL.Query().Get("count")); rawCount != "" {
		parsed, err := strconv.Atoi(rawCount)
		if err != nil || parsed <= 0 {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "invalid count", "code": "invalid_count"})
			return
		}
		count = parsed
	}
	if count > 500 {
		count = 500
	}

	if !isAllowedMonitorRegion(region) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid region", "code": "invalid_region"})
		return
	}

	modeAliases := map[string]string{
		"pool":                  "pool",
		"pool_endpoint":         "pool",
		"geoip":                 "geoip",
		"geoip_region":          "geoip",
		"geoip_region_endpoint": "geoip",
		"android":               "android",
		"android_proxy":         "android",
		"android_global":        "android",
		"android_global_proxy":  "android",
		"multi":                 "multi-port",
		"multi-port":            "multi-port",
		"multi_port":            "multi-port",
		"multi-port_node_list":  "multi-port",
	}
	if normalizedMode, ok := modeAliases[mode]; ok {
		mode = normalizedMode
	}
	if mode != "pool" && mode != "geoip" && mode != "multi-port" && mode != "android" {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid mode", "code": "invalid_mode"})
		return
	}

	formatAliases := map[string]string{
		"host_port":   "host_port",
		"host:port":   "host_port",
		"adb_command": "adb_command",
		"adb shell settings put global http_proxy host:port": "adb_command",
		"http_no_auth":                         "http_no_auth",
		"http://host:port":                     "http_no_auth",
		"socks5_url":                           "socks5_url",
		"socks5://username:password@host:port": "socks5_url",
		"socks5_no_auth":                       "socks5_no_auth",
		"socks5://host:port":                   "socks5_no_auth",
		"csv":                                  "csv",
		"host,port,username,password":          "csv",
		"pipe":                                 "pipe",
		"host|port|username|password":          "pipe",
		"curl_command":                         "curl_command",
		"curl -x http://username:password@host:port":       "curl_command",
		"python_requests_json":                             "python_requests_json",
		"clash_yaml":                                       "clash_yaml",
		"host_port_user_pass":                              "host_port_user_pass",
		"host:port:username:password":                      "host_port_user_pass",
		"user_pass_at_host_port":                           "user_pass_at_host_port",
		"username:password@host:port":                      "user_pass_at_host_port",
		"http_url":                                         "http_url",
		"http://username:password@host:port":               "http_url",
		"host_port_user_pass_refresh_remark":               "host_port_user_pass_refresh_remark",
		"host:port:username:password[refresh_url]{remark}": "host_port_user_pass_refresh_remark",
		"user_pass_at_host_port_refresh_remark":            "user_pass_at_host_port_refresh_remark",
		"username:password@host:port[refresh_url]{remark}": "user_pass_at_host_port_refresh_remark",
		"json": "json",
	}
	if normalizedFormat, ok := formatAliases[format]; ok {
		format = normalizedFormat
	}
	if format != "host_port" &&
		format != "adb_command" &&
		format != "http_no_auth" &&
		format != "socks5_url" &&
		format != "socks5_no_auth" &&
		format != "csv" &&
		format != "pipe" &&
		format != "curl_command" &&
		format != "python_requests_json" &&
		format != "clash_yaml" &&
		format != "host_port_user_pass" &&
		format != "user_pass_at_host_port" &&
		format != "http_url" &&
		format != "host_port_user_pass_refresh_remark" &&
		format != "user_pass_at_host_port_refresh_remark" &&
		format != "json" {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid format", "code": "invalid_format"})
		return
	}

	entries, warnings, effectiveFormat, err := s.buildExtractorEntries(region, mode, format, count, reveal)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": err.Error(), "code": "extractor_error"})
		return
	}

	canReveal := true
	if p, ok := principalFromRequest(r); ok {
		canReveal = roleAtLeast(p.Role, "admin")
	}
	writeJSON(w, map[string]any{
		"region":                region,
		"mode":                  mode,
		"requested_format":      format,
		"effective_format":      effectiveFormat,
		"masked":                !reveal,
		"requested_count":       count,
		"output_count":          len(entries),
		"warnings":              warnings,
		"entries":               entries,
		"supports_reveal":       canReveal,
		"copy_requires_confirm": reveal,
	})
}

func (s *Server) buildExtractorEntries(region, mode, format string, count int, reveal bool) ([]any, []string, string, error) {
	s.cfgMu.RLock()
	var cfgCopy *config.Config
	if s.cfgSrc != nil {
		copyVal := *s.cfgSrc
		cfgCopy = &copyVal
	}
	s.cfgMu.RUnlock()
	if cfgCopy == nil {
		return nil, nil, format, errors.New("配置未初始化")
	}

	candidates := make([]extractorProxyEntry, 0)
	warnings := make([]string, 0)

	switch mode {
	case "pool":
		if (cfgCopy.Mode != "pool" && cfgCopy.Mode != "hybrid") || cfgCopy.Listener.Port == 0 {
			return nil, nil, format, errors.New("pool endpoint 未启用")
		}
		candidates = append(candidates, extractorProxyEntry{
			Host:     s.resolveLocalHost(cfgCopy.Listener.Address),
			Port:     cfgCopy.Listener.Port,
			Username: cfgCopy.Listener.Username,
			Password: cfgCopy.Listener.Password,
			Mode:     "pool",
			Region:   "all",
			Remark:   "pool-endpoint",
		})
	case "geoip":
		if !cfgCopy.GeoIP.Enabled || cfgCopy.GeoIP.Port == 0 {
			return nil, nil, format, errors.New("geoip region endpoint 未启用")
		}
		host := s.resolveLocalHost(cfgCopy.GeoIP.Listen)
		if region == "all" {
			candidates = append(candidates, extractorProxyEntry{
				Host:     host,
				Port:     cfgCopy.GeoIP.Port,
				Username: cfgCopy.Listener.Username,
				Password: cfgCopy.Listener.Password,
				Mode:     "geoip",
				Region:   "all",
				Remark:   "geoip-all",
			})
		} else {
			username := cfgCopy.Listener.Username
			if username != "" {
				username = fmt.Sprintf("%s-%s", username, region)
			}
			candidates = append(candidates, extractorProxyEntry{
				Host:     host,
				Port:     cfgCopy.GeoIP.Port,
				Username: username,
				Password: cfgCopy.Listener.Password,
				Mode:     "geoip",
				Region:   region,
				Remark:   fmt.Sprintf("geoip-%s", region),
			})
		}
	case "multi-port":
		if cfgCopy.Mode != "multi-port" && cfgCopy.Mode != "hybrid" {
			return nil, nil, format, errors.New("multi-port node list 未启用")
		}
		snapshots := s.mgr.SnapshotFiltered(true)
		for _, snap := range snapshots {
			if snap.ListenAddress == "" || snap.Port == 0 {
				continue
			}
			if region != "all" && !extractorSnapshotMatchesRegion(snap, region) {
				continue
			}
			candidates = append(candidates, extractorProxyEntry{
				Host:     s.resolveLocalHost(snap.ListenAddress),
				Port:     snap.Port,
				Username: s.cfg.ProxyUsername,
				Password: s.cfg.ProxyPassword,
				Mode:     "multi-port",
				Region:   extractorBestRegion(snap),
				Remark:   snap.Name,
				NodeName: snap.Name,
				NodeTag:  snap.Tag,
			})
		}
		if len(candidates) > 1 {
			mathrand.Shuffle(len(candidates), func(i, j int) {
				candidates[i], candidates[j] = candidates[j], candidates[i]
			})
		}
	case "android":
		if !cfgCopy.AndroidProxy.Enabled {
			return nil, nil, format, errors.New("android global proxy 未启用")
		}
		host := s.resolveLocalHost(cfgCopy.AndroidProxy.Listen)
		if host == "127.0.0.1" {
			warnings = append(warnings, "当前输出默认按 adb reverse 场景使用 127.0.0.1；若手机直连电脑，请改成电脑局域网 IP")
		}
		androidUsedPorts := s.androidExtractorUsedPorts(cfgCopy)
		androidRegionPorts := androidports.RegionPortsAvoiding(cfgCopy.AndroidProxy, androidUsedPorts)
		appendEntry := func(reg string) {
			port := androidRegionPorts[reg]
			if port == 0 {
				return
			}
			candidates = append(candidates, extractorProxyEntry{
				Host:   host,
				Port:   port,
				Mode:   "android",
				Region: reg,
				Remark: fmt.Sprintf("android-%s", reg),
			})
		}
		configuredRegions := s.androidConfiguredRegions()
		if region == "all" {
			for _, reg := range androidExtractorRegions() {
				if !configuredRegions[reg] {
					continue
				}
				appendEntry(reg)
			}
		} else if configuredRegions[region] {
			appendEntry(region)
		}
	}

	if len(candidates) == 0 {
		return nil, warnings, format, errors.New("没有可用的代理条目")
	}

	if len(candidates) > count {
		candidates = candidates[:count]
	}

	effectiveFormat := format
	if mode == "geoip" && format != "http_url" && format != "json" {
		effectiveFormat = "http_url"
		warnings = append(warnings, "GeoIP 地区入口使用用户名后缀选区，只能导出完整 URL 或 JSON，已自动切换")
	}
	if mode == "android" && format != "host_port" && format != "adb_command" && format != "json" {
		effectiveFormat = "host_port"
		warnings = append(warnings, "Android 全局代理只接受 host:port，已自动切换为 host:port 格式")
	}

	result := make([]any, 0, len(candidates))
	for _, candidate := range candidates {
		result = append(result, formatExtractorEntry(candidate, effectiveFormat, reveal))
	}
	return result, warnings, effectiveFormat, nil
}

func (s *Server) androidConfiguredRegions() map[string]bool {
	configured := make(map[string]bool)
	if s == nil || s.mgr == nil {
		return configured
	}
	for _, snap := range s.mgr.SnapshotFiltered(false) {
		region := extractorBestRegion(snap)
		if region != "" {
			configured[region] = true
		}
	}
	return configured
}

func (s *Server) resolveLocalHost(addr string) string {
	host := strings.TrimSpace(addr)
	if host == "" || host == "0.0.0.0" || host == "::" {
		if extIP, _, _, _ := s.getSettings(); strings.TrimSpace(extIP) != "" {
			return strings.TrimSpace(extIP)
		}
		return "127.0.0.1"
	}
	return host
}

func extractorBestRegion(snap Snapshot) string {
	if strings.TrimSpace(snap.Region) != "" {
		return strings.ToLower(strings.TrimSpace(snap.Region))
	}
	return "other"
}

func (s *Server) androidExtractorUsedPorts(cfg *config.Config) []uint16 {
	ports := make([]uint16, 0)
	if cfg != nil {
		for _, node := range cfg.Nodes {
			if node.Port != 0 {
				ports = append(ports, node.Port)
			}
		}
	}
	if s != nil && s.mgr != nil {
		for _, snap := range s.mgr.Snapshot() {
			if snap.Port != 0 {
				ports = append(ports, snap.Port)
			}
		}
	}
	return ports
}

func extractorSnapshotMatchesRegion(snap Snapshot, region string) bool {
	region = strings.ToLower(strings.TrimSpace(region))
	if region == "" || region == "all" {
		return true
	}
	snapshotRegion := strings.ToLower(strings.TrimSpace(snap.Region))
	if snapshotRegion != "" && snapshotRegion != geoip.RegionOther {
		return snapshotRegion == region
	}
	haystack := strings.ToLower(strings.Join([]string{
		snap.Region,
		snap.Country,
		snap.Name,
		snap.Tag,
	}, " "))
	tokens := make(map[string]struct{})
	for _, part := range strings.FieldsFunc(haystack, func(r rune) bool {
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
	matchesKnown := func(code string) bool {
		if _, ok := tokens[code]; ok {
			return true
		}
		for _, alias := range geoip.RegionAliases(code) {
			alias = strings.ToLower(strings.TrimSpace(alias))
			if alias != "" && strings.Contains(haystack, alias) {
				return true
			}
		}
		for _, alias := range cityAliases[code] {
			if strings.Contains(haystack, alias) {
				return true
			}
		}
		return false
	}
	if region == geoip.RegionOther {
		for _, known := range geoip.AllRegions() {
			if known == geoip.RegionOther {
				continue
			}
			if matchesKnown(known) {
				return false
			}
		}
		return true
	}
	return matchesKnown(region)
}

func formatExtractorEntry(entry extractorProxyEntry, format string, reveal bool) any {
	user := entry.Username
	pass := entry.Password
	if !reveal && pass != "" {
		pass = "***"
	}
	hostPort := fmt.Sprintf("%s:%d", entry.Host, entry.Port)
	authPart := ""
	if user != "" || pass != "" {
		authPart = fmt.Sprintf("%s:%s", user, pass)
	}
	fullURL := fmt.Sprintf("http://%s", hostPort)
	if authPart != "" {
		fullURL = fmt.Sprintf("http://%s@%s", authPart, hostPort)
	}
	if entry.Path != "" {
		fullURL += entry.Path
	}
	suffix := ""
	if entry.RefreshURL != "" {
		suffix += "[" + entry.RefreshURL + "]"
	}
	if entry.Remark != "" {
		suffix += "{" + entry.Remark + "}"
	}

	switch format {
	case "host_port":
		return hostPort
	case "adb_command":
		return fmt.Sprintf("adb shell settings put global http_proxy %s", hostPort)
	case "http_no_auth":
		return fmt.Sprintf("http://%s", hostPort)
	case "socks5_url":
		if authPart == "" {
			return fmt.Sprintf("socks5://%s", hostPort)
		}
		return fmt.Sprintf("socks5://%s@%s", authPart, hostPort)
	case "socks5_no_auth":
		return fmt.Sprintf("socks5://%s", hostPort)
	case "csv":
		return fmt.Sprintf("%s,%d,%s,%s", entry.Host, entry.Port, user, pass)
	case "pipe":
		return fmt.Sprintf("%s|%d|%s|%s", entry.Host, entry.Port, user, pass)
	case "curl_command":
		return fmt.Sprintf("curl -x %s http://cp.cloudflare.com/generate_204", fullURL)
	case "python_requests_json":
		return map[string]any{
			"http":  fullURL,
			"https": fullURL,
		}
	case "clash_yaml":
		name := entry.Remark
		if name == "" {
			name = fmt.Sprintf("%s-%d", entry.Region, entry.Port)
		}
		return map[string]any{
			"name":     name,
			"type":     "http",
			"server":   entry.Host,
			"port":     entry.Port,
			"username": user,
			"password": pass,
		}
	case "host_port_user_pass":
		if authPart == "" {
			return hostPort
		}
		return fmt.Sprintf("%s:%s:%s", hostPort, user, pass)
	case "user_pass_at_host_port":
		if authPart == "" {
			return hostPort
		}
		return fmt.Sprintf("%s@%s", authPart, hostPort)
	case "http_url":
		return fullURL
	case "host_port_user_pass_refresh_remark":
		base := hostPort
		if authPart != "" {
			base = fmt.Sprintf("%s:%s:%s", hostPort, user, pass)
		}
		return base + suffix
	case "user_pass_at_host_port_refresh_remark":
		base := hostPort
		if authPart != "" {
			base = fmt.Sprintf("%s@%s", authPart, hostPort)
		}
		return base + suffix
	case "json":
		return map[string]any{
			"host":        entry.Host,
			"port":        entry.Port,
			"username":    user,
			"password":    pass,
			"path":        entry.Path,
			"region":      entry.Region,
			"mode":        entry.Mode,
			"remark":      entry.Remark,
			"refresh_url": entry.RefreshURL,
			"node_name":   entry.NodeName,
			"node_tag":    entry.NodeTag,
			"url":         fullURL,
		}
	}
	return fullURL
}

// handleManagementAPIKeys manages management API keys.
//
//	GET    — list keys (admin; includes secret for mask+copy UI)
//	POST   — create auto-generated key (default role=read)
//	PATCH  — update one key: role / enabled / rename / rotate
//	DELETE — revoke by name
func (s *Server) handleManagementAPIKeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.cfgMu.RLock()
		keys := append([]config.APIKeyConfig(nil), s.cfg.APIKeys...)
		s.cfgMu.RUnlock()
		writeJSON(w, map[string]any{"api_keys": apiKeyPublicList(keys, true)})
	case http.MethodPost:
		var req struct {
			Name    string `json:"name"`
			Role    string `json:"role"`
			Enabled *bool  `json:"enabled"`
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if len(bytes.TrimSpace(body)) > 0 {
			if err := decodeSingleJSONBytes(body, &req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "请求格式错误", "code": "invalid_request"})
				return
			}
		}
		role, err := normalizeAPIKeyRole(req.Role)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": err.Error(), "code": "invalid_role"})
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" {
			name = fmt.Sprintf("key-%s", time.Now().UTC().Format("20060102-150405"))
		}
		plain, err := generateAPIKeySecret()
		if err != nil {
			s.logger.Printf("generate api key: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"error": "生成失败", "code": "generate_failed"})
			return
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		en := enabled
		entry := config.APIKeyConfig{Name: name, Key: plain, Role: role, Enabled: &en}

		s.cfgMu.Lock()
		if s.cfgSrc == nil {
			s.cfgMu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"error": "配置存储未初始化", "code": "config_store_uninitialized"})
			return
		}
		for _, k := range s.cfgSrc.Management.APIKeys {
			if strings.EqualFold(strings.TrimSpace(k.Name), name) {
				s.cfgMu.Unlock()
				w.WriteHeader(http.StatusConflict)
				writeJSON(w, map[string]any{"error": "名称已存在", "code": "duplicate_name"})
				return
			}
		}
		if len(config.ManagementConfig{APIKeys: s.cfgSrc.Management.APIKeys}.EnabledAPIKeys()) == 0 &&
			strings.TrimSpace(s.cfgSrc.Management.Password) == "" && enabled {
			s.cfgMu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{
				"error": "创建 API Key 前请先设置 management.password",
				"code":  "password_required_with_api_keys",
			})
			return
		}
		prev := append([]config.APIKeyConfig(nil), s.cfgSrc.Management.APIKeys...)
		s.cfgSrc.Management.APIKeys = append(s.cfgSrc.Management.APIKeys, entry)
		if err := s.commitAPIKeysLocked(prev); err != nil {
			s.cfgMu.Unlock()
			status, code := apiKeySaveError(err)
			w.WriteHeader(status)
			writeJSON(w, map[string]any{"error": err.Error(), "code": code})
			return
		}
		s.cfgMu.Unlock()
		writeJSON(w, map[string]any{
			"message": "API Key 已创建",
			"api_key": apiKeyPublicItem(entry, true),
		})
	case http.MethodPatch, http.MethodPut:
		// PATCH /api/management/api-keys?name=old-name
		// body: { name?, role?, enabled?, rotate? }
		oldName := strings.TrimSpace(r.URL.Query().Get("name"))
		if oldName == "" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "缺少 name 查询参数", "code": "missing_name"})
			return
		}
		var req struct {
			Name    *string `json:"name"`
			Role    *string `json:"role"`
			Enabled *bool   `json:"enabled"`
			Rotate  bool    `json:"rotate"`
		}
		if err := decodeSingleJSONBody(r, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "请求格式错误", "code": "invalid_request"})
			return
		}
		s.cfgMu.Lock()
		if s.cfgSrc == nil {
			s.cfgMu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"error": "配置存储未初始化", "code": "config_store_uninitialized"})
			return
		}
		idx := -1
		for i, k := range s.cfgSrc.Management.APIKeys {
			if strings.EqualFold(strings.TrimSpace(k.Name), oldName) {
				idx = i
				break
			}
		}
		if idx < 0 {
			s.cfgMu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]any{"error": "未找到该 key", "code": "not_found"})
			return
		}
		entry := s.cfgSrc.Management.APIKeys[idx]
		var rotatedPlain string
		if req.Name != nil {
			newName := strings.TrimSpace(*req.Name)
			if newName == "" {
				s.cfgMu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "名称不能为空", "code": "invalid_name"})
				return
			}
			for i, k := range s.cfgSrc.Management.APIKeys {
				if i == idx {
					continue
				}
				if strings.EqualFold(strings.TrimSpace(k.Name), newName) {
					s.cfgMu.Unlock()
					w.WriteHeader(http.StatusConflict)
					writeJSON(w, map[string]any{"error": "名称已存在", "code": "duplicate_name"})
					return
				}
			}
			entry.Name = newName
		}
		if req.Role != nil {
			role, err := normalizeAPIKeyRole(*req.Role)
			if err != nil {
				s.cfgMu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": err.Error(), "code": "invalid_role"})
				return
			}
			entry.Role = role
		}
		if req.Enabled != nil {
			en := *req.Enabled
			entry.Enabled = &en
		}
		if req.Rotate {
			plain, err := generateAPIKeySecret()
			if err != nil {
				s.cfgMu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
				writeJSON(w, map[string]any{"error": "轮换失败", "code": "generate_failed"})
				return
			}
			entry.Key = plain
			rotatedPlain = plain
		}
		// Re-enabling keys still requires password when none enabled yet after change.
		prev := append([]config.APIKeyConfig(nil), s.cfgSrc.Management.APIKeys...)
		s.cfgSrc.Management.APIKeys[idx] = entry
		if err := s.commitAPIKeysLocked(prev); err != nil {
			s.cfgMu.Unlock()
			status, code := apiKeySaveError(err)
			w.WriteHeader(status)
			writeJSON(w, map[string]any{"error": err.Error(), "code": code})
			return
		}
		s.cfgMu.Unlock()
		item := apiKeyPublicItem(entry, true)
		if rotatedPlain != "" {
			item["key"] = rotatedPlain
			item["hint"] = maskAPIKeyHint(rotatedPlain)
			item["rotated"] = true
		}
		writeJSON(w, map[string]any{
			"message": "API Key 已更新",
			"api_key": item,
		})
	case http.MethodDelete:
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "缺少 name", "code": "missing_name"})
			return
		}
		s.cfgMu.Lock()
		if s.cfgSrc == nil {
			s.cfgMu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"error": "配置存储未初始化", "code": "config_store_uninitialized"})
			return
		}
		keys := s.cfgSrc.Management.APIKeys
		out := make([]config.APIKeyConfig, 0, len(keys))
		found := false
		for _, k := range keys {
			if strings.EqualFold(strings.TrimSpace(k.Name), name) {
				found = true
				continue
			}
			out = append(out, k)
		}
		if !found {
			s.cfgMu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]any{"error": "未找到该 key", "code": "not_found"})
			return
		}
		prev := append([]config.APIKeyConfig(nil), s.cfgSrc.Management.APIKeys...)
		s.cfgSrc.Management.APIKeys = out
		if err := s.commitAPIKeysLocked(prev); err != nil {
			s.cfgMu.Unlock()
			status, code := apiKeySaveError(err)
			w.WriteHeader(status)
			writeJSON(w, map[string]any{"error": err.Error(), "code": code})
			return
		}
		s.cfgMu.Unlock()
		writeJSON(w, map[string]any{"message": "已删除", "name": name})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
	}
}

// commitAPIKeysLocked normalizes + saves API keys. Caller holds cfgMu write lock.
// On failure, restores prev into cfgSrc.Management.APIKeys.
func (s *Server) commitAPIKeysLocked(prev []config.APIKeyConfig) error {
	if err := s.cfgSrc.NormalizeManagementAuth(); err != nil {
		s.cfgSrc.Management.APIKeys = prev
		return err
	}
	if err := s.cfgSrc.SaveSettings(); err != nil {
		s.cfgSrc.Management.APIKeys = prev
		return fmt.Errorf("保存失败: %w", err)
	}
	s.cfg.APIKeys = append([]config.APIKeyConfig(nil), s.cfgSrc.Management.APIKeys...)
	return nil
}

func apiKeySaveError(err error) (int, string) {
	if err == nil {
		return http.StatusOK, ""
	}
	msg := err.Error()
	if strings.Contains(msg, "password is required") {
		return http.StatusBadRequest, "password_required_with_api_keys"
	}
	if strings.Contains(msg, "保存失败") {
		return http.StatusInternalServerError, "save_settings_failed"
	}
	return http.StatusBadRequest, "invalid_management_auth"
}

func normalizeAPIKeyRole(role string) (string, error) {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		return "read", nil
	}
	if role != "read" && role != "admin" {
		return "", fmt.Errorf("role 只能是 read 或 admin")
	}
	return role, nil
}

func apiKeyPublicItem(k config.APIKeyConfig, includeSecret bool) map[string]any {
	item := map[string]any{
		"name":    k.Name,
		"role":    k.Role,
		"enabled": k.EnabledValue(),
		"key_set": strings.TrimSpace(k.Key) != "",
		"hint":    maskAPIKeyHint(k.Key),
	}
	if includeSecret {
		item["key"] = k.Key
	}
	return item
}

func apiKeyPublicList(keys []config.APIKeyConfig, includeSecret bool) []map[string]any {
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, apiKeyPublicItem(k, includeSecret))
	}
	return out
}

// generateAPIKeySecret returns a URL-safe opaque key: epk_<48 hex chars>.
func generateAPIKeySecret() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "epk_" + hex.EncodeToString(buf), nil
}

// handleSettings handles GET/PUT for dynamic settings (external_ip, probe_target, skip_cert_verify, log).
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		if gate, ok := s.nodeMgr.(interface{ LockConfigEdits() func() }); ok {
			defer gate.LockConfigEdits()()
		}
	}
	switch r.Method {
	case http.MethodGet:
		extIP, probeTarget, skipCertVerify, logCfg := s.getSettings()

		// Read full config for extended fields
		s.cfgMu.RLock()
		cfg := s.cfgSrc
		apiKeys := append([]config.APIKeyConfig(nil), s.cfg.APIKeys...)
		corsOrigins := append([]string(nil), s.cfg.CORSOrigins...)
		s.cfgMu.RUnlock()

		principal, ok := principalFromRequest(r)
		// Missing principal only happens for direct unit-test handler calls
		// (no withRole middleware). Treat as open admin for GET redaction only;
		// PUT uses a stricter check below.
		if !ok {
			principal = authPrincipal{Role: "admin", Via: "open"}
			ok = true
		}
		isAdmin := ok && roleAtLeast(principal.Role, "admin")

		resp := map[string]any{
			"external_ip":      extIP,
			"probe_target":     probeTarget,
			"skip_cert_verify": skipCertVerify,
			"log": map[string]any{
				"output":      logCfg.Output,
				"file":        logCfg.File,
				"max_size":    logCfg.MaxSize,
				"max_backups": logCfg.MaxBackups,
				"max_age":     logCfg.MaxAge,
				"compress":    logCfg.Compress,
			},
			"geoip": map[string]any{
				"enabled":              false,
				"database_path":        "",
				"listen":               "",
				"port":                 0,
				"auto_update_enabled":  false,
				"auto_update_interval": "",
			},
			"quality_check": map[string]any{
				"enabled":                false,
				"interval":               "",
				"region":                 "all",
				"count":                  500,
				"include_unavailable":    true,
				"retry_failed":           false,
				"cloudflare_timeout":     config.DefaultCloudflareTimeout.String(),
				"cloudflare_concurrency": config.DefaultCloudflareConcurrency,
			},
			"free_proxy_sources":        []any{},
			"free_proxy_max_nodes":      0,
			"free_proxy_download_proxy": "",
			"free_proxy_filter": map[string]any{
				"enabled":        false,
				"min_tier":       "simple_web",
				"workers":        nodesource.DefaultFilterWorkers,
				"timeout":        "2s",
				"max_candidates": 0,
				"probes": map[string]any{
					"http":  "http://cp.cloudflare.com/generate_204",
					"https": "https://example.com/",
				},
			},
			"free_proxy_cache": map[string]any{
				"enabled":          true,
				"path":             "",
				"refresh_on_start": true,
				"auto_reload":      true,
				"workers":          4,
				"max_age":          "6h0m0s",
			},
		}

		if cfg != nil {
			resp["mode"] = settingsCoreMode(cfg.Mode)
			listenerPass := ""
			multiPass := ""
			if isAdmin {
				listenerPass = cfg.Listener.Password
				multiPass = cfg.MultiPort.Password
			}
			resp["listener"] = map[string]any{
				"address":  cfg.Listener.Address,
				"port":     cfg.Listener.Port,
				"username": cfg.Listener.Username,
				"password": listenerPass,
			}
			resp["multi_port"] = map[string]any{
				"address":   cfg.MultiPort.Address,
				"base_port": cfg.MultiPort.BasePort,
				"username":  cfg.MultiPort.Username,
				"password":  multiPass,
			}
			resp["android_proxy"] = map[string]any{
				"enabled":      cfg.AndroidProxy.Enabled,
				"listen":       cfg.AndroidProxy.Listen,
				"base_port":    cfg.AndroidProxy.BasePort,
				"region_ports": cfg.AndroidProxy.RegionPorts,
			}
			resp["pool"] = map[string]any{
				"mode":                         settingsPoolMode(cfg.Pool.Mode),
				"failure_threshold":            settingsPositiveInt(cfg.Pool.FailureThreshold, 3),
				"blacklist_duration":           positiveDurationString(cfg.Pool.BlacklistDuration),
				"multiport_failure_threshold":  cfg.Pool.EffectiveMultiportFailureThreshold(),
				"multiport_blacklist_duration": positiveDurationString(cfg.Pool.EffectiveMultiportBlacklistDuration()),
			}
			resp["management"] = map[string]any{
				"listen":       cfg.Management.Listen,
				"password":     "",
				"password_set": strings.TrimSpace(cfg.Management.Password) != "",
				"api_keys":     redactAPIKeys(apiKeys),
				"cors_origins": corsOrigins,
			}
			resp["geoip"] = map[string]any{
				"enabled":              cfg.GeoIP.Enabled,
				"database_path":        cfg.GeoIP.DatabasePath,
				"listen":               cfg.GeoIP.Listen,
				"port":                 cfg.GeoIP.Port,
				"auto_update_enabled":  cfg.GeoIP.AutoUpdateEnabled,
				"auto_update_interval": positiveDurationString(cfg.GeoIP.AutoUpdateInterval),
			}
			// Subscription URLs are secrets — only admin sees them.
			if isAdmin {
				resp["subscriptions"] = cfg.Subscriptions
				var nodes []config.NodeConfig
				if s.nodeMgr != nil {
					nodes, _ = s.nodeMgr.ListConfigNodes(r.Context())
				}
				resp["subscription_names"] = config.SubscriptionNamesForNodes(cfg.Subscriptions, nodes)
			} else {
				resp["subscriptions"] = []string{}
				resp["subscriptions_count"] = len(cfg.Subscriptions)
			}
			resp["subscription_refresh"] = map[string]any{
				"enabled":  cfg.SubscriptionRefresh.Enabled,
				"interval": positiveDurationString(cfg.SubscriptionRefresh.Interval),
			}

			resp["free_proxy_sources"] = settingsFreeProxySourcesForRole(cfg.FreeProxySources, isAdmin)
			resp["free_proxy_max_nodes"] = cfg.FreeProxyMaxNodes
			if isAdmin {
				resp["free_proxy_download_proxy"] = cfg.FreeProxyDownloadProxy
			} else {
				resp["free_proxy_download_proxy"] = ""
				resp["free_proxy_download_proxy_set"] = strings.TrimSpace(cfg.FreeProxyDownloadProxy) != ""
			}
			filter := cfg.FreeProxyFilter.Normalized()
			resp["free_proxy_filter"] = map[string]any{
				"enabled":              filter.Enabled,
				"min_tier":             filter.MinTier,
				"workers":              filter.Workers,
				"timeout":              positiveDurationString(filter.Timeout),
				"max_candidates":       filter.MaxCandidates,
				"max_probe_candidates": filter.MaxProbeCandidates,
				"probes": map[string]any{
					"http":  filter.Probes.HTTP,
					"https": filter.Probes.HTTPS,
				},
			}
			cache := cfg.FreeProxyCache.Normalized(cfg.FilePath(), len(cfg.FreeProxySources) > 0)
			resp["free_proxy_cache"] = map[string]any{
				"enabled":          cache.EnabledValue(),
				"path":             cache.Path,
				"refresh_on_start": cache.RefreshOnStartValue(),
				"auto_reload":      cache.AutoReloadValue(),
				"workers":          cache.Workers,
				"max_age":          positiveDurationString(cache.MaxAge),
			}

			q := cfg.QualityCheck.Normalized()
			resp["quality_check"] = map[string]any{
				"enabled":                q.Enabled,
				"interval":               positiveDurationString(q.Interval),
				"region":                 q.Region,
				"count":                  q.Count,
				"include_unavailable":    q.IncludeUnavailable,
				"retry_failed":           q.RetryFailed,
				"cloudflare_timeout":     positiveDurationString(q.CloudflareTimeout),
				"cloudflare_concurrency": q.CloudflareConcurrency,
			}
		} else {
			resp["management"] = map[string]any{
				"listen":       s.cfg.Listen,
				"password":     "",
				"password_set": strings.TrimSpace(s.cfg.Password) != "",
				"api_keys":     redactAPIKeys(apiKeys),
				"cors_origins": corsOrigins,
			}
		}
		writeJSON(w, resp)
	case http.MethodPut:
		// PUT is admin-only when a principal is present.
		// Direct unit-test handler calls have no principal:
		//   - allow if no API keys are configured (legacy password/open tests)
		//   - deny if API keys are configured (external-auth threat model)
		if p, ok := principalFromRequest(r); ok {
			if !roleAtLeast(p.Role, "admin") {
				w.WriteHeader(http.StatusForbidden)
				writeJSON(w, map[string]any{"error": "权限不足", "code": "forbidden"})
				return
			}
		} else {
			s.cfgMu.RLock()
			hasKeys := len(config.ManagementConfig{APIKeys: s.cfg.APIKeys}.EnabledAPIKeys()) > 0
			s.cfgMu.RUnlock()
			if hasKeys {
				w.WriteHeader(http.StatusUnauthorized)
				writeJSON(w, map[string]any{"error": "未授权，请先登录", "code": "unauthorized"})
				return
			}
		}
		var req struct {
			ExternalIP     string `json:"external_ip"`
			ProbeTarget    string `json:"probe_target"`
			SkipCertVerify bool   `json:"skip_cert_verify"`
			Mode           string `json:"mode,omitempty"`
			Listener       *struct {
				Address  string `json:"address"`
				Port     uint16 `json:"port"`
				Username string `json:"username"`
				Password string `json:"password"`
			} `json:"listener,omitempty"`
			MultiPort *struct {
				Address  string `json:"address"`
				BasePort uint16 `json:"base_port"`
				Username string `json:"username"`
				Password string `json:"password"`
			} `json:"multi_port,omitempty"`
			AndroidProxy *struct {
				Enabled     bool              `json:"enabled"`
				Listen      string            `json:"listen"`
				BasePort    uint16            `json:"base_port"`
				RegionPorts map[string]uint16 `json:"region_ports"`
			} `json:"android_proxy,omitempty"`
			Pool *struct {
				Mode                       string `json:"mode"`
				FailureThreshold           int    `json:"failure_threshold"`
				BlacklistDuration          string `json:"blacklist_duration"`
				MultiportFailureThreshold  int    `json:"multiport_failure_threshold"`
				MultiportBlacklistDuration string `json:"multiport_blacklist_duration"`
			} `json:"pool,omitempty"`
			Management *struct {
				Listen        string                `json:"listen"`
				Password      string                `json:"password"`
				ClearPassword bool                  `json:"clear_password"`
				APIKeys       []config.APIKeyConfig `json:"api_keys"`
				CORSOrigins   []string              `json:"cors_origins"`
			} `json:"management,omitempty"`
			Log *struct {
				Output     string `json:"output"`
				MaxSize    int    `json:"max_size"`
				MaxBackups int    `json:"max_backups"`
				MaxAge     int    `json:"max_age"`
				Compress   bool   `json:"compress"`
			} `json:"log"`
			GeoIP *struct {
				Enabled            bool   `json:"enabled"`
				DatabasePath       string `json:"database_path"`
				Listen             string `json:"listen"`
				Port               uint16 `json:"port"`
				AutoUpdateEnabled  bool   `json:"auto_update_enabled"`
				AutoUpdateInterval string `json:"auto_update_interval"`
			} `json:"geoip"`
			QualityCheck *struct {
				Enabled               bool   `json:"enabled"`
				Interval              string `json:"interval"`
				Region                string `json:"region"`
				Count                 int    `json:"count"`
				IncludeUnavailable    bool   `json:"include_unavailable"`
				RetryFailed           bool   `json:"retry_failed"`
				CloudflareTimeout     string `json:"cloudflare_timeout"`
				CloudflareConcurrency int    `json:"cloudflare_concurrency"`
			} `json:"quality_check"`
			Subscriptions       []string `json:"subscriptions"`
			SubscriptionRefresh *struct {
				Enabled  bool   `json:"enabled"`
				Interval string `json:"interval"`
			} `json:"subscription_refresh,omitempty"`
			FreeProxySources       []nodesourceSourceConfigRequest `json:"free_proxy_sources"`
			FreeProxyMaxNodes      *int                            `json:"free_proxy_max_nodes"`
			FreeProxyDownloadProxy *string                         `json:"free_proxy_download_proxy"`
			FreeProxyFilter        *freeProxyFilterRequest         `json:"free_proxy_filter"`
			FreeProxyCache         *freeProxyCacheRequest          `json:"free_proxy_cache"`
		}
		body, err := readJSONBodyMap(r, &req)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "请求格式错误", "code": "invalid_request"})
			return
		}

		extIP := strings.TrimSpace(req.ExternalIP)
		probeTarget := strings.TrimSpace(req.ProbeTarget)
		hasExternalIP := hasJSONKey(body, "external_ip")
		hasProbeTarget := hasJSONKey(body, "probe_target")
		hasSkipCertVerify := hasJSONKey(body, "skip_cert_verify")
		hasSubscriptions := hasJSONKey(body, "subscriptions")
		hasMode := hasJSONKey(body, "mode")
		hasListenerAddress := hasNestedJSONKey(body, "listener", "address")
		hasListenerPort := hasNestedJSONKey(body, "listener", "port")
		hasListenerUsername := hasNestedJSONKey(body, "listener", "username")
		hasListenerPassword := hasNestedJSONKey(body, "listener", "password")
		hasMultiPortAddress := hasNestedJSONKey(body, "multi_port", "address")
		hasMultiPortBasePort := hasNestedJSONKey(body, "multi_port", "base_port")
		hasMultiPortUsername := hasNestedJSONKey(body, "multi_port", "username")
		hasMultiPortPassword := hasNestedJSONKey(body, "multi_port", "password")
		hasAndroidProxyEnabled := hasNestedJSONKey(body, "android_proxy", "enabled")
		hasAndroidProxyListen := hasNestedJSONKey(body, "android_proxy", "listen")
		hasAndroidProxyBasePort := hasNestedJSONKey(body, "android_proxy", "base_port")
		hasAndroidProxyRegionPorts := hasNestedJSONKey(body, "android_proxy", "region_ports")
		hasPoolMode := hasNestedJSONKey(body, "pool", "mode")
		hasPoolFailureThreshold := hasNestedJSONKey(body, "pool", "failure_threshold")
		hasPoolBlacklistDuration := hasNestedJSONKey(body, "pool", "blacklist_duration")
		hasPoolMultiportFailureThreshold := hasNestedJSONKey(body, "pool", "multiport_failure_threshold")
		hasPoolMultiportBlacklistDuration := hasNestedJSONKey(body, "pool", "multiport_blacklist_duration")
		hasManagementListen := hasNestedJSONKey(body, "management", "listen")
		hasManagementPassword := hasNestedJSONKey(body, "management", "password")
		hasManagementClearPassword := hasNestedJSONKey(body, "management", "clear_password")
		hasManagementAPIKeys := hasNestedJSONKey(body, "management", "api_keys")
		hasManagementCORSOrigins := hasNestedJSONKey(body, "management", "cors_origins")
		hasGeoIPEnabled := hasNestedJSONKey(body, "geoip", "enabled")
		hasGeoIPDatabasePath := hasNestedJSONKey(body, "geoip", "database_path")
		hasGeoIPListen := hasNestedJSONKey(body, "geoip", "listen")
		hasGeoIPPort := hasNestedJSONKey(body, "geoip", "port")
		hasGeoIPAutoUpdateEnabled := hasNestedJSONKey(body, "geoip", "auto_update_enabled")
		hasLogOutput := hasNestedJSONKey(body, "log", "output")
		hasLogMaxSize := hasNestedJSONKey(body, "log", "max_size")
		hasLogMaxBackups := hasNestedJSONKey(body, "log", "max_backups")
		hasLogMaxAge := hasNestedJSONKey(body, "log", "max_age")
		hasLogCompress := hasNestedJSONKey(body, "log", "compress")
		hasQualityEnabled := hasNestedJSONKey(body, "quality_check", "enabled")
		hasQualityIntervalKey := hasNestedJSONKey(body, "quality_check", "interval")
		hasQualityRegion := hasNestedJSONKey(body, "quality_check", "region")
		hasQualityCount := hasNestedJSONKey(body, "quality_check", "count")
		hasQualityIncludeUnavailable := hasNestedJSONKey(body, "quality_check", "include_unavailable")
		hasQualityRetryFailed := hasNestedJSONKey(body, "quality_check", "retry_failed")
		hasQualityCloudflareTimeout := hasNestedJSONKey(body, "quality_check", "cloudflare_timeout")
		hasQualityCloudflareConcurrency := hasNestedJSONKey(body, "quality_check", "cloudflare_concurrency")
		hasSubscriptionRefreshEnabled := hasNestedJSONKey(body, "subscription_refresh", "enabled")
		hasSubscriptionRefreshInterval := hasNestedJSONKey(body, "subscription_refresh", "interval")
		hasFreeProxyFilterMinTier := hasNestedJSONKey(body, "free_proxy_filter", "min_tier")
		hasFreeProxyFilterWorkers := hasNestedJSONKey(body, "free_proxy_filter", "workers")
		hasFreeProxyFilterTimeout := hasNestedJSONKey(body, "free_proxy_filter", "timeout")
		hasFreeProxyFilterMaxCandidates := hasNestedJSONKey(body, "free_proxy_filter", "max_candidates")
		hasFreeProxyFilterMaxProbeCandidates := hasNestedJSONKey(body, "free_proxy_filter", "max_probe_candidates")
		hasFreeProxyCacheWorkers := hasNestedJSONKey(body, "free_proxy_cache", "workers")
		hasFreeProxyCacheMaxAge := hasNestedJSONKey(body, "free_proxy_cache", "max_age")
		hasFreeProxyDownloadProxy := hasJSONKey(body, "free_proxy_download_proxy")

		logCfg := config.LogConfig{}
		hasLogCfg := false
		oldManagementListen := ""
		savedExternalIP := ""
		savedProbeTarget := ""
		savedSkipCertVerify := false
		if req.Log != nil {
			if hasLogMaxSize && req.Log.MaxSize <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的日志文件大小", "code": "invalid_log_max_size"})
				return
			}
			if hasLogMaxBackups && req.Log.MaxBackups <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的日志备份数量", "code": "invalid_log_max_backups"})
				return
			}
			if hasLogMaxAge && req.Log.MaxAge <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的日志保留天数", "code": "invalid_log_max_age"})
				return
			}
			logCfg = config.LogConfig{
				Output:     req.Log.Output,
				MaxSize:    req.Log.MaxSize,
				MaxBackups: req.Log.MaxBackups,
				MaxAge:     req.Log.MaxAge,
				Compress:   req.Log.Compress,
			}
			hasLogCfg = true
		}
		if hasMode && !isAllowedCoreMode(req.Mode) {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "无效的运行模式", "code": "invalid_mode"})
			return
		}
		if req.Pool != nil {
			if hasPoolMode && !isAllowedPoolMode(req.Pool.Mode) {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的节点池模式", "code": "invalid_pool_mode"})
				return
			}
			if hasPoolFailureThreshold && req.Pool.FailureThreshold <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的节点池失败阈值", "code": "invalid_pool_failure_threshold"})
				return
			}
			if hasPoolMultiportFailureThreshold && req.Pool.MultiportFailureThreshold < 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的多端口失败阈值", "code": "invalid_pool_multiport_failure_threshold"})
				return
			}
		}
		var poolBlacklistDuration time.Duration
		if req.Pool != nil && hasPoolBlacklistDuration && strings.TrimSpace(req.Pool.BlacklistDuration) != "" {
			d, err := time.ParseDuration(req.Pool.BlacklistDuration)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": fmt.Sprintf("无效的节点池黑名单时长: %v", err), "code": "invalid_pool_blacklist_duration"})
				return
			}
			if d <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "节点池黑名单时长必须大于 0", "code": "invalid_pool_blacklist_duration"})
				return
			}
			poolBlacklistDuration = d
		}
		var poolMultiportBlacklistDuration time.Duration
		if req.Pool != nil && hasPoolMultiportBlacklistDuration && strings.TrimSpace(req.Pool.MultiportBlacklistDuration) != "" {
			d, err := time.ParseDuration(req.Pool.MultiportBlacklistDuration)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": fmt.Sprintf("无效的多端口黑名单时长: %v", err), "code": "invalid_pool_multiport_blacklist_duration"})
				return
			}
			if d <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "多端口黑名单时长必须大于 0", "code": "invalid_pool_multiport_blacklist_duration"})
				return
			}
			poolMultiportBlacklistDuration = d
		}
		var geoIPAutoUpdateInterval time.Duration
		if req.GeoIP != nil && strings.TrimSpace(req.GeoIP.AutoUpdateInterval) != "" {
			d, err := time.ParseDuration(req.GeoIP.AutoUpdateInterval)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": fmt.Sprintf("无效的 GeoIP 自动更新间隔: %v", err), "code": "invalid_geoip_auto_update_interval"})
				return
			}
			if d <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "GeoIP 自动更新间隔必须大于 0", "code": "invalid_geoip_auto_update_interval"})
				return
			}
			geoIPAutoUpdateInterval = d
		}
		if req.FreeProxyMaxNodes != nil && *req.FreeProxyMaxNodes < 0 {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "免费源全局节点上限不能为负数", "code": "invalid_free_proxy_max_nodes"})
			return
		}
		if req.FreeProxyFilter != nil {
			if hasFreeProxyFilterMinTier && !isAllowedFreeProxyMinTier(req.FreeProxyFilter.MinTier) {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的免费源筛选最低等级", "code": "invalid_free_proxy_filter_min_tier"})
				return
			}
			if hasFreeProxyFilterWorkers && req.FreeProxyFilter.Workers <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的免费源筛选并发数", "code": "invalid_free_proxy_filter_workers"})
				return
			}
			if hasFreeProxyFilterMaxCandidates && req.FreeProxyFilter.MaxCandidates < 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的免费源筛选候选上限", "code": "invalid_free_proxy_filter_max_candidates"})
				return
			}
			if hasFreeProxyFilterMaxProbeCandidates && req.FreeProxyFilter.MaxProbeCandidates < 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的免费源探测候选上限", "code": "invalid_free_proxy_filter_max_probe_candidates"})
				return
			}
			if hasFreeProxyFilterTimeout && strings.TrimSpace(req.FreeProxyFilter.Timeout) != "" {
				d, err := time.ParseDuration(req.FreeProxyFilter.Timeout)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"error": fmt.Sprintf("无效的免费源筛选超时: %v", err), "code": "invalid_free_proxy_filter_timeout"})
					return
				}
				if d <= 0 {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"error": "免费源筛选超时必须大于 0", "code": "invalid_free_proxy_filter_timeout"})
					return
				}
			}
		}
		if req.FreeProxyCache != nil {
			if hasFreeProxyCacheWorkers && req.FreeProxyCache.Workers <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的免费源缓存并发数", "code": "invalid_free_proxy_cache_workers"})
				return
			}
			if hasFreeProxyCacheMaxAge && strings.TrimSpace(req.FreeProxyCache.MaxAge) != "" {
				d, err := time.ParseDuration(req.FreeProxyCache.MaxAge)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"error": fmt.Sprintf("无效的免费源缓存时长: %v", err), "code": "invalid_free_proxy_cache_max_age"})
					return
				}
				if d <= 0 {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"error": "免费源缓存时长必须大于 0", "code": "invalid_free_proxy_cache_max_age"})
					return
				}
			}
		}
		var sourceConfigs []nodesource.SourceConfig
		if req.FreeProxySources != nil {
			var err error
			sourceConfigs, err = sourceConfigsFromRequest(req.FreeProxySources)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": err.Error(), "code": "invalid_free_proxy_source"})
				return
			}
		}
		var qualityInterval time.Duration
		hasQualityInterval := false
		var cloudflareTimeout time.Duration
		hasCloudflareTimeout := false
		var subscriptionRefreshInterval time.Duration
		hasSubscriptionRefreshIntervalValue := false
		if req.QualityCheck != nil {
			if hasQualityRegion {
				qualityRegion := strings.ToLower(strings.TrimSpace(req.QualityCheck.Region))
				if qualityRegion == "" {
					qualityRegion = config.DefaultQualityCheckRegion
				}
				if !isAllowedMonitorRegion(qualityRegion) {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"error": "无效的质量检测区域", "code": "invalid_quality_region"})
					return
				}
				req.QualityCheck.Region = qualityRegion
			}
			if hasQualityCount && req.QualityCheck.Count <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的质量检测数量", "code": "invalid_quality_count"})
				return
			}
			if hasQualityCloudflareConcurrency && req.QualityCheck.CloudflareConcurrency <= 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "无效的 CF 并发数", "code": "invalid_cloudflare_concurrency"})
				return
			}
			if hasQualityIntervalKey && strings.TrimSpace(req.QualityCheck.Interval) != "" {
				d, err := time.ParseDuration(req.QualityCheck.Interval)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"error": fmt.Sprintf("无效的质量检测间隔: %v", err), "code": "invalid_quality_interval"})
					return
				}
				if d <= 0 {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"error": "质量检测间隔必须大于 0", "code": "invalid_quality_interval"})
					return
				}
				qualityInterval = d
				hasQualityInterval = true
			}
			if hasQualityCloudflareTimeout && strings.TrimSpace(req.QualityCheck.CloudflareTimeout) != "" {
				d, err := time.ParseDuration(req.QualityCheck.CloudflareTimeout)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"error": fmt.Sprintf("无效的 CF 超时: %v", err), "code": "invalid_cloudflare_timeout"})
					return
				}
				if d <= 0 {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"error": "CF 超时必须大于 0", "code": "invalid_cloudflare_timeout"})
					return
				}
				cloudflareTimeout = d
				hasCloudflareTimeout = true
			}
		}
		var cleanSubscriptions []string
		if hasSubscriptions {
			for _, u := range req.Subscriptions {
				u = strings.TrimSpace(u)
				if u == "" {
					continue
				}
				if err := validateSubscriptionURL(u); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"error": err.Error(), "code": "invalid_subscription_url"})
					return
				}
				cleanSubscriptions = append(cleanSubscriptions, u)
			}
		}
		if req.SubscriptionRefresh != nil && hasSubscriptionRefreshInterval && strings.TrimSpace(req.SubscriptionRefresh.Interval) != "" {
			d, err := time.ParseDuration(req.SubscriptionRefresh.Interval)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": fmt.Sprintf("无效的订阅刷新间隔: %v", err), "code": "invalid_subscription_interval"})
				return
			}
			if d < 5*time.Minute {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "订阅刷新间隔不能小于 5 分钟", "code": "subscription_interval_too_short"})
				return
			}
			subscriptionRefreshInterval = d
			hasSubscriptionRefreshIntervalValue = true
		}

		s.cfgMu.Lock()
		if s.cfgSrc == nil {
			s.cfgMu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"error": "配置存储未初始化", "code": "config_store_uninitialized"})
			return
		}

		oldManagementListen = s.cfg.Listen
		newManagementListen := ""
		if req.Management != nil && hasManagementListen {
			newManagementListen = strings.TrimSpace(req.Management.Listen)
		}
		if oldManagementListen != "" && newManagementListen != "" && newManagementListen != strings.TrimSpace(oldManagementListen) {
			ln, err := net.Listen("tcp", newManagementListen)
			if err != nil {
				s.cfgMu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": fmt.Sprintf("管理端口热切换失败: listen %s: %v", newManagementListen, err), "code": "management_rebind_failed"})
				return
			}
			_ = ln.Close()
		}
		oldManagementPassword := s.cfgSrc.Management.Password
		oldCoreSignature := coreReloadSignature(s.cfgSrc)
		oldFreeProxySignature := freeProxyRefreshSignature(s.cfgSrc)
		oldFreeProxyRefreshable := freeProxyRefreshable(s.cfgSrc)
		oldHasEnabledFreeProxySources := hasEnabledFreeProxySourceConfigs(s.cfgSrc.FreeProxySources)

		if hasExternalIP {
			s.cfg.ExternalIP = extIP
			s.cfgSrc.ExternalIP = extIP
		}
		if hasProbeTarget {
			s.cfg.ProbeTarget = probeTarget
			s.cfgSrc.Management.ProbeTarget = probeTarget
		}
		if hasSkipCertVerify {
			s.cfg.SkipCertVerify = req.SkipCertVerify
			s.cfgSrc.SkipCertVerify = req.SkipCertVerify
		}

		if req.GeoIP != nil {
			if hasGeoIPEnabled {
				s.cfgSrc.GeoIP.Enabled = req.GeoIP.Enabled
			}
		}
		geoipEnabled := s.cfgSrc.GeoIP.Enabled
		if geoipEnabled && s.cfgSrc.GeoIP.DatabasePath == "" {
			s.cfgSrc.GeoIP.DatabasePath = "./GeoLite2-Country.mmdb"
			s.cfgSrc.GeoIP.AutoUpdateEnabled = true
			s.cfgSrc.GeoIP.AutoUpdateInterval = 24 * time.Hour
		}
		if hasLogCfg {
			if hasLogOutput {
				s.cfgSrc.Log.Output = logCfg.Output
			}
			if hasLogMaxSize && logCfg.MaxSize > 0 {
				s.cfgSrc.Log.MaxSize = logCfg.MaxSize
			}
			if hasLogMaxBackups && logCfg.MaxBackups > 0 {
				s.cfgSrc.Log.MaxBackups = logCfg.MaxBackups
			}
			if hasLogMaxAge && logCfg.MaxAge > 0 {
				s.cfgSrc.Log.MaxAge = logCfg.MaxAge
			}
			if hasLogCompress {
				s.cfgSrc.Log.Compress = logCfg.Compress
			}
		}
		if hasMode {
			s.cfgSrc.Mode = normalizeCoreMode(req.Mode)
		}
		if req.Listener != nil {
			if hasListenerAddress {
				s.cfgSrc.Listener.Address = req.Listener.Address
			}
			if hasListenerPort {
				s.cfgSrc.Listener.Port = req.Listener.Port
			}
			if hasListenerUsername {
				s.cfgSrc.Listener.Username = req.Listener.Username
			}
			if hasListenerPassword {
				s.cfgSrc.Listener.Password = req.Listener.Password
			}
		}
		if req.MultiPort != nil {
			if hasMultiPortAddress {
				s.cfgSrc.MultiPort.Address = req.MultiPort.Address
			}
			if hasMultiPortBasePort {
				s.cfgSrc.MultiPort.BasePort = req.MultiPort.BasePort
			}
			if hasMultiPortUsername {
				s.cfgSrc.MultiPort.Username = req.MultiPort.Username
			}
			if hasMultiPortPassword {
				s.cfgSrc.MultiPort.Password = req.MultiPort.Password
			}
		}
		if req.AndroidProxy != nil {
			if hasAndroidProxyEnabled {
				s.cfgSrc.AndroidProxy.Enabled = req.AndroidProxy.Enabled
			}
			if hasAndroidProxyListen {
				s.cfgSrc.AndroidProxy.Listen = req.AndroidProxy.Listen
			}
			if hasAndroidProxyBasePort {
				s.cfgSrc.AndroidProxy.BasePort = req.AndroidProxy.BasePort
			}
			if hasAndroidProxyRegionPorts {
				s.cfgSrc.AndroidProxy.RegionPorts = req.AndroidProxy.RegionPorts
			}
		}
		if req.Pool != nil {
			if hasPoolMode {
				s.cfgSrc.Pool.Mode = req.Pool.Mode
			}
			if hasPoolFailureThreshold {
				s.cfgSrc.Pool.FailureThreshold = req.Pool.FailureThreshold
			}
			if hasPoolBlacklistDuration && strings.TrimSpace(req.Pool.BlacklistDuration) != "" {
				s.cfgSrc.Pool.BlacklistDuration = poolBlacklistDuration
			}
			if hasPoolMultiportFailureThreshold {
				s.cfgSrc.Pool.MultiportFailureThreshold = req.Pool.MultiportFailureThreshold
			}
			if hasPoolMultiportBlacklistDuration && strings.TrimSpace(req.Pool.MultiportBlacklistDuration) != "" {
				s.cfgSrc.Pool.MultiportBlacklistDuration = poolMultiportBlacklistDuration
			}
		}
		if req.Management != nil {
			if hasManagementListen && strings.TrimSpace(req.Management.Listen) != "" {
				s.cfgSrc.Management.Listen = strings.TrimSpace(req.Management.Listen)
			}
			if hasManagementClearPassword && req.Management.ClearPassword {
				s.cfgSrc.Management.Password = ""
			} else if hasManagementPassword && strings.TrimSpace(req.Management.Password) != "" {
				s.cfgSrc.Management.Password = req.Management.Password
			}
			if hasManagementAPIKeys {
				// JSON null unmarshals to nil; treat as omit (preserve keys).
				// Explicit empty array [] still clears all keys via mergeAPIKeys.
				if req.Management.APIKeys != nil {
					merged, err := mergeAPIKeys(s.cfgSrc.Management.APIKeys, req.Management.APIKeys)
					if err != nil {
						s.cfgMu.Unlock()
						w.WriteHeader(http.StatusBadRequest)
						writeJSON(w, map[string]any{"error": err.Error(), "code": "invalid_api_keys"})
						return
					}
					s.cfgSrc.Management.APIKeys = merged
				}
			}
			if hasManagementCORSOrigins {
				s.cfgSrc.Management.CORSOrigins = append([]string(nil), req.Management.CORSOrigins...)
			}
		}
		if req.GeoIP != nil {
			if hasGeoIPDatabasePath {
				s.cfgSrc.GeoIP.DatabasePath = req.GeoIP.DatabasePath
			}
			if hasGeoIPListen {
				s.cfgSrc.GeoIP.Listen = req.GeoIP.Listen
			}
			if hasGeoIPPort {
				s.cfgSrc.GeoIP.Port = req.GeoIP.Port
			}
			if hasGeoIPAutoUpdateEnabled {
				s.cfgSrc.GeoIP.AutoUpdateEnabled = req.GeoIP.AutoUpdateEnabled
			}
			if strings.TrimSpace(req.GeoIP.AutoUpdateInterval) != "" {
				s.cfgSrc.GeoIP.AutoUpdateInterval = geoIPAutoUpdateInterval
			}
		}
		oldSubscriptions := copyStringSlice(s.cfgSrc.Subscriptions)
		if hasSubscriptions {
			s.cfgSrc.Subscriptions = cleanSubscriptions
		}
		if req.FreeProxySources != nil {
			s.cfgSrc.FreeProxySources = sourceConfigs
		}
		if req.FreeProxyMaxNodes != nil {
			s.cfgSrc.FreeProxyMaxNodes = *req.FreeProxyMaxNodes
		}
		if hasFreeProxyDownloadProxy && req.FreeProxyDownloadProxy != nil {
			s.cfgSrc.FreeProxyDownloadProxy = *req.FreeProxyDownloadProxy
		}
		if req.FreeProxyFilter != nil {
			s.cfgSrc.FreeProxyFilter = freeProxyFilterFromRequest(req.FreeProxyFilter, s.cfgSrc.FreeProxyFilter, body)
		}
		if req.FreeProxyCache != nil {
			s.cfgSrc.FreeProxyCache = freeProxyCacheFromRequest(req.FreeProxyCache, s.cfgSrc.FreeProxyCache, body)
		}
		if req.FreeProxySources != nil && req.FreeProxyCache == nil && !oldHasEnabledFreeProxySources && hasEnabledFreeProxySourceConfigs(s.cfgSrc.FreeProxySources) {
			enabled := true
			s.cfgSrc.FreeProxyCache.Enabled = &enabled
		}
		if req.QualityCheck != nil {
			resolvedQuality := s.cfgSrc.QualityCheck
			if hasQualityEnabled {
				resolvedQuality.Enabled = req.QualityCheck.Enabled
			}
			if hasQualityInterval {
				resolvedQuality.Interval = qualityInterval
			}
			if hasQualityRegion {
				resolvedQuality.Region = req.QualityCheck.Region
			}
			if hasQualityCount {
				resolvedQuality.Count = req.QualityCheck.Count
			}
			if hasQualityIncludeUnavailable {
				resolvedQuality.IncludeUnavailable = req.QualityCheck.IncludeUnavailable
			}
			if hasQualityRetryFailed {
				resolvedQuality.RetryFailed = req.QualityCheck.RetryFailed
			}
			if hasCloudflareTimeout {
				resolvedQuality.CloudflareTimeout = cloudflareTimeout
			}
			if hasQualityCloudflareConcurrency {
				resolvedQuality.CloudflareConcurrency = req.QualityCheck.CloudflareConcurrency
			}
			s.cfgSrc.QualityCheck = resolvedQuality.Normalized()
		}
		subscriptionURLsChanged := hasSubscriptions && !stringSlicesEqual(oldSubscriptions, s.cfgSrc.Subscriptions)
		subscriptionConfigChanged := subscriptionURLsChanged
		oldSubscriptionEnabled := s.cfgSrc.SubscriptionRefresh.Enabled
		if req.SubscriptionRefresh != nil {
			oldSubscriptionRefresh := s.cfgSrc.SubscriptionRefresh
			if hasSubscriptionRefreshEnabled {
				s.cfgSrc.SubscriptionRefresh.Enabled = req.SubscriptionRefresh.Enabled
			}
			if hasSubscriptionRefreshIntervalValue {
				s.cfgSrc.SubscriptionRefresh.Interval = subscriptionRefreshInterval
			}
			subscriptionConfigChanged = subscriptionConfigChanged || oldSubscriptionRefresh.Enabled != s.cfgSrc.SubscriptionRefresh.Enabled || oldSubscriptionRefresh.Interval != s.cfgSrc.SubscriptionRefresh.Interval
		}
		managementPasswordTouched := req.Management != nil && ((hasManagementClearPassword && req.Management.ClearPassword) || (hasManagementPassword && strings.TrimSpace(req.Management.Password) != ""))
		// Validate password/api_keys invariant before committing runtime password
		// or persisting. Covers clear_password with remaining keys, and key edits.
		if req.Management != nil && (managementPasswordTouched || hasManagementAPIKeys || hasManagementCORSOrigins) {
			if err := s.cfgSrc.NormalizeManagementAuth(); err != nil {
				if managementPasswordTouched {
					s.cfgSrc.Management.Password = oldManagementPassword
				}
				s.cfgMu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": err.Error(), "code": "invalid_management_auth"})
				return
			}
		}
		if managementPasswordTouched && s.cfgSrc.Management.Password != oldManagementPassword {
			s.cfg.Password = s.cfgSrc.Management.Password
			s.sessionMu.Lock()
			s.sessions = make(map[string]*Session)
			s.persistSessionsLocked()
			s.sessionMu.Unlock()
		}
		if req.Management != nil && (hasManagementAPIKeys || hasManagementCORSOrigins) {
			s.cfg.APIKeys = append([]config.APIKeyConfig(nil), s.cfgSrc.Management.APIKeys...)
			s.cfg.CORSOrigins = append([]string(nil), s.cfgSrc.Management.CORSOrigins...)
		}
		if s.cfgSrc.Mode == "multi-port" || s.cfgSrc.Mode == "hybrid" {
			s.cfg.ProxyUsername = s.cfgSrc.MultiPort.Username
			s.cfg.ProxyPassword = s.cfgSrc.MultiPort.Password
		} else {
			s.cfg.ProxyUsername = s.cfgSrc.Listener.Username
			s.cfg.ProxyPassword = s.cfgSrc.Listener.Password
		}
		if hasManagementListen {
			newManagementListen = s.cfgSrc.Management.Listen
		}
		if err := s.cfgSrc.SaveSettings(); err != nil {
			s.cfgMu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"error": fmt.Sprintf("保存配置失败: %v", err), "code": "save_settings_failed"})
			return
		}
		freeProxySignatureChanged := oldFreeProxySignature != freeProxyRefreshSignature(s.cfgSrc)
		needFreeProxyRefresh := freeProxySignatureChanged && freeProxyRefreshable(s.cfgSrc)
		needReload := oldCoreSignature != coreReloadSignature(s.cfgSrc)
		savedExternalIP = s.cfgSrc.ExternalIP
		savedProbeTarget = s.cfgSrc.Management.ProbeTarget
		savedSkipCertVerify = s.cfgSrc.SkipCertVerify
		if freeProxySignatureChanged {
			if needFreeProxyRefresh {
				// Free-proxy source/filter/cache changes are applied through the
				// refresh pipeline. That pipeline starts an async reload only when it
				// actually writes a new cache. Reporting need_reload=true here would
				// make the UI think an immediate core reload is pending even when a
				// fresh cache was reused and no runtime change is needed.
				needReload = false
			} else {
				// If the new free-proxy config cannot refresh (cache disabled or no
				// enabled sources), a previously refreshable runtime still needs a
				// reload to remove or recompose any loaded free-proxy nodes.
				needReload = oldFreeProxyRefreshable
			}
		}
		s.cfgMu.Unlock()

		reboundListen := ""
		managementRebound := false
		if oldManagementListen != "" && strings.TrimSpace(newManagementListen) != "" && strings.TrimSpace(newManagementListen) != strings.TrimSpace(oldManagementListen) {
			listen, changed, err := s.rebindHTTPServer(newManagementListen)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": fmt.Sprintf("管理端口热切换失败: %v", err), "code": "management_rebind_failed"})
				return
			}
			reboundListen = listen
			managementRebound = changed
			s.cfgMu.Lock()
			if s.cfgSrc != nil {
				s.cfgSrc.Management.Listen = listen
				_ = s.cfgSrc.SaveSettings()
			}
			s.cfgMu.Unlock()
		}
		s.applyQualityRuntimeConfig(s.cfgSrc)
		s.ensureQualityScheduler()
		subscriptionRefreshStarted := false
		if subscriptionConfigChanged && s.subRefresher != nil && s.cfgSrc != nil {
			urls := copyStringSlice(s.cfgSrc.Subscriptions)
			enabled := s.cfgSrc.SubscriptionRefresh.Enabled
			interval := s.cfgSrc.SubscriptionRefresh.Interval
			shouldRefreshSubscriptions := enabled && len(urls) > 0 && (subscriptionURLsChanged || oldSubscriptionEnabled != enabled)
			if shouldRefreshSubscriptions {
				subscriptionRefreshStarted = true
				go func() {
					if err := s.subRefresher.UpdateConfigAndRefresh(urls, enabled, interval); err != nil && s.logger != nil {
						s.logger.Printf("❌ subscription settings refresh failed: %v", err)
					}
				}()
			} else {
				s.subRefresher.UpdateConfig(urls, enabled, interval)
			}
		}

		reloadStarted := false
		reloadStatus := s.currentReloadStatus()
		reloadError := ""
		freeProxyRefreshStarted := false
		freeProxyRefreshStatus := s.currentFreeProxyRefreshStatus()
		freeProxyRefreshError := ""
		if needFreeProxyRefresh {
			status, started, err := s.startFreeProxyRefresh("settings")
			freeProxyRefreshStarted = started
			freeProxyRefreshStatus = status
			if err != nil {
				freeProxyRefreshError = err.Error()
			}
		} else {
			if freeProxySignatureChanged {
				status, _, err := s.startFreeProxyRefresh("settings")
				freeProxyRefreshStatus = status
				if err != nil {
					freeProxyRefreshError = err.Error()
				}
			}
			if needReload && s.nodeMgr != nil {
				status, started, err := s.startAsyncReload("settings")
				reloadStarted = started
				reloadStatus = status
				if err != nil {
					reloadError = err.Error()
				}
			} else if needReload {
				reloadError = "节点管理未启用"
			}
		}

		writeJSON(w, map[string]any{
			"message":                      "设置已保存",
			"external_ip":                  savedExternalIP,
			"probe_target":                 savedProbeTarget,
			"skip_cert_verify":             savedSkipCertVerify,
			"need_reload":                  needReload,
			"reload_started":               reloadStarted,
			"reload_status":                reloadStatus,
			"reload_error":                 reloadError,
			"free_proxy_refresh_needed":    needFreeProxyRefresh,
			"free_proxy_refresh_started":   freeProxyRefreshStarted,
			"free_proxy_refresh_pending":   freeProxyRefreshStatus.Pending,
			"subscription_refresh_started": subscriptionRefreshStarted,
			"free_proxy_refresh_status":    freeProxyRefreshStatus,
			"free_proxy_refresh_error":     freeProxyRefreshError,
			"management_rebound":           managementRebound,
			"management_listen":            reboundListen,
			"management_url_hint":          managementURLHint(r, reboundListen),
		})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
	}
}

func managementURLHint(r *http.Request, listen string) string {
	listen = strings.TrimSpace(listen)
	if listen == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		requestHost := r.Host
		if h, _, err := net.SplitHostPort(requestHost); err == nil && h != "" {
			host = h
		} else if requestHost != "" {
			host = strings.Split(requestHost, ":")[0]
		} else {
			host = "127.0.0.1"
		}
	}
	return fmt.Sprintf("%s://%s", requestScheme(r), net.JoinHostPort(host, port))
}

func requestScheme(r *http.Request) string {
	if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		return strings.Split(proto, ",")[0]
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

func readJSONBodyMap(r *http.Request, v any) (map[string]json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if err := decodeSingleJSONBody(r, &raw); err != nil {
		return nil, err
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return nil, err
	}
	return raw, nil
}

func hasJSONKey(raw map[string]json.RawMessage, key string) bool {
	_, ok := raw[key]
	return ok
}

// handleSubscriptionStatus returns the current subscription refresh status.
func (s *Server) handleSubscriptionStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}

	if s.subRefresher == nil {
		writeJSON(w, map[string]any{
			"enabled":        false,
			"message":        "订阅刷新未启用",
			"node_count":     s.runtimeSubscriptionNodeCount(),
			"is_refreshing":  false,
			"nodes_modified": false,
		})
		return
	}

	status := s.subRefresher.Status()
	nodeCount := status.NodeCount
	if runtimeCount := s.runtimeSubscriptionNodeCount(); runtimeCount > nodeCount {
		nodeCount = runtimeCount
	}
	writeJSON(w, map[string]any{
		"enabled":        true,
		"last_refresh":   status.LastRefresh,
		"next_refresh":   status.NextRefresh,
		"node_count":     nodeCount,
		"last_error":     status.LastError,
		"refresh_count":  status.RefreshCount,
		"is_refreshing":  status.IsRefreshing,
		"nodes_modified": status.NodesModified,
	})
}

func (s *Server) runtimeSubscriptionNodeCount() int {
	if s == nil || s.mgr == nil {
		return 0
	}
	count := 0
	for _, snap := range s.mgr.Snapshot() {
		if strings.EqualFold(strings.TrimSpace(snap.Source), string(config.NodeSourceSubscription)) {
			count++
		}
	}
	return count
}

// handleSubscriptionRefresh triggers an immediate subscription refresh.
func (s *Server) handleSubscriptionRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}

	if s.subRefresher == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, map[string]any{"error": "订阅刷新未启用", "code": "subscription_refresh_disabled"})
		return
	}

	status := s.subRefresher.Status()
	nodeCount := status.NodeCount
	if runtimeCount := s.runtimeSubscriptionNodeCount(); runtimeCount > nodeCount {
		nodeCount = runtimeCount
	}
	if status.IsRefreshing {
		writeJSON(w, map[string]any{
			"message":    "订阅刷新已在运行",
			"started":    false,
			"status":     status,
			"node_count": nodeCount,
		})
		return
	}

	go func() {
		if err := s.subRefresher.RefreshNow(); err != nil && s.logger != nil {
			s.logger.Printf("❌ subscription refresh failed: %v", err)
		}
	}()

	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]any{
		"message":    "订阅刷新已在后台启动",
		"started":    true,
		"status":     status,
		"node_count": nodeCount,
	})
}

// handleSubscriptionConfig handles GET/PUT for subscription configuration.
func (s *Server) handleSubscriptionConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		if gate, ok := s.nodeMgr.(interface{ LockConfigEdits() func() }); ok {
			defer gate.LockConfigEdits()()
		}
	}
	switch r.Method {
	case http.MethodGet:
		s.cfgMu.RLock()
		var urls []string
		var enabled bool
		var interval string
		if s.cfgSrc != nil {
			urls = s.cfgSrc.Subscriptions
			enabled = s.cfgSrc.SubscriptionRefresh.Enabled
			interval = s.cfgSrc.SubscriptionRefresh.Interval.String()
		}
		s.cfgMu.RUnlock()
		writeJSON(w, map[string]any{
			"subscriptions": urls,
			"enabled":       enabled,
			"interval":      interval,
		})

	case http.MethodPut:
		var req struct {
			Subscriptions []string `json:"subscriptions"`
			Enabled       bool     `json:"enabled"`
			Interval      string   `json:"interval"` // e.g. "1h", "30m"
		}
		if err := decodeSingleJSONBody(r, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "请求格式错误", "code": "invalid_request"})
			return
		}

		// Parse interval before mutating config. Silent fallback makes the UI
		// report a successful save while using a different interval than the user
		// submitted.
		interval, err := time.ParseDuration(req.Interval)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": fmt.Sprintf("无效的订阅刷新间隔: %v", err), "code": "invalid_subscription_interval"})
			return
		}
		if interval < 5*time.Minute {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "订阅刷新间隔不能小于 5 分钟", "code": "subscription_interval_too_short"})
			return
		}

		// Clean URLs
		var cleanURLs []string
		for _, u := range req.Subscriptions {
			u = strings.TrimSpace(u)
			if u != "" {
				if err := validateSubscriptionURL(u); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"error": err.Error(), "code": "invalid_subscription_url"})
					return
				}
				cleanURLs = append(cleanURLs, u)
			}
		}

		// Update in-memory config and persist to disk. Capture the previous
		// subscription runtime knobs so we can avoid unnecessary synchronous
		// refreshes for no-op saves or interval-only changes.
		s.cfgMu.Lock()
		oldURLs := []string(nil)
		oldEnabled := false
		oldInterval := time.Duration(0)
		if s.cfgSrc != nil {
			oldURLs = copyStringSlice(s.cfgSrc.Subscriptions)
			oldEnabled = s.cfgSrc.SubscriptionRefresh.Enabled
			oldInterval = s.cfgSrc.SubscriptionRefresh.Interval

			s.cfgSrc.Subscriptions = cleanURLs
			s.cfgSrc.SubscriptionRefresh.Enabled = req.Enabled
			s.cfgSrc.SubscriptionRefresh.Interval = interval
			// Always persist to disk regardless of subscription manager state
			if err := s.cfgSrc.SaveSettings(); err != nil {
				s.cfgMu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
				writeJSON(w, map[string]any{"error": fmt.Sprintf("保存配置失败: %v", err), "code": "save_subscription_config_failed"})
				return
			}
		}
		s.cfgMu.Unlock()

		urlsChanged := !stringSlicesEqual(oldURLs, cleanURLs)
		enabledChanged := oldEnabled != req.Enabled
		intervalChanged := oldInterval != interval
		configChanged := urlsChanged || enabledChanged || intervalChanged
		refreshTriggered := false

		// Hot-reload subscription manager. Only URL/enabled changes require a
		// blocking refresh because they can change the active node set. Interval-only
		// changes update the scheduler without re-fetching subscriptions.
		if s.subRefresher != nil {
			shouldRefresh := req.Enabled && len(cleanURLs) > 0 && (urlsChanged || enabledChanged)
			if shouldRefresh {
				refreshTriggered = true
				go func(urls []string, enabled bool, interval time.Duration) {
					if err := s.subRefresher.UpdateConfigAndRefresh(urls, enabled, interval); err != nil && s.logger != nil {
						s.logger.Printf("❌ subscription config refresh failed: %v", err)
					}
				}(copyStringSlice(cleanURLs), req.Enabled, interval)
			} else if urlsChanged || enabledChanged || intervalChanged {
				s.subRefresher.UpdateConfig(cleanURLs, req.Enabled, interval)
			}
		}

		nodeCount := s.runtimeSubscriptionNodeCount()
		if s.subRefresher != nil {
			status := s.subRefresher.Status()
			if status.NodeCount > nodeCount {
				nodeCount = status.NodeCount
			}
		}
		message := "订阅配置已保存"
		if refreshTriggered {
			message = "订阅配置已保存，刷新已在后台启动"
		} else if configChanged {
			message = "订阅配置已保存，调度已更新"
		}
		writeJSON(w, map[string]any{
			"message":           message,
			"subscriptions":     cleanURLs,
			"enabled":           req.Enabled,
			"interval":          interval.String(),
			"node_count":        nodeCount,
			"config_changed":    configChanged,
			"refresh_triggered": refreshTriggered,
		})

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
	}
}

func validateSubscriptionURL(raw string) error {
	return validateHTTPURL("订阅地址", raw)
}

func validateHTTPURL(label, raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("无效的%s: %s", label, raw)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		return nil
	default:
		return fmt.Errorf("%s只支持 http/https: %s", label, raw)
	}
}

// nodePayload is the JSON request body for node CRUD operations.
type nodePayload struct {
	Name     string `json:"name"`
	URI      string `json:"uri"`
	Port     uint16 `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
}

func (p nodePayload) toConfig() config.NodeConfig {
	return config.NodeConfig{
		Name:     p.Name,
		URI:      p.URI,
		Port:     p.Port,
		Username: p.Username,
		Password: p.Password,
	}
}

// handleConfigNodes handles GET (list) and POST (create) for config nodes.
func (s *Server) handleConfigNodes(w http.ResponseWriter, r *http.Request) {
	if !s.ensureNodeManager(w) {
		return
	}

	switch r.Method {
	case http.MethodGet:
		nodes, err := s.nodeMgr.ListConfigNodes(r.Context())
		if err != nil {
			s.respondNodeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"nodes": nodes})
	case http.MethodPost:
		var payload nodePayload
		if err := decodeSingleJSONBody(r, &payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "请求格式错误", "code": "invalid_request"})
			return
		}
		node, err := s.nodeMgr.CreateNode(r.Context(), payload.toConfig())
		if err != nil {
			s.respondNodeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"node": node, "message": "节点已添加，请点击重载使配置生效", "need_reload": true})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
	}
}

// handleConfigNodeItem handles PUT (update) and DELETE for a specific config node.
func (s *Server) handleConfigNodeItem(w http.ResponseWriter, r *http.Request) {
	if !s.ensureNodeManager(w) {
		return
	}

	namePart := strings.TrimPrefix(r.URL.Path, "/api/nodes/config/")
	nodeName, err := url.PathUnescape(namePart)
	if err != nil || nodeName == "" {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "节点名称无效", "code": "invalid_node_name"})
		return
	}

	switch r.Method {
	case http.MethodPut:
		var payload nodePayload
		if err := decodeSingleJSONBody(r, &payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "请求格式错误", "code": "invalid_request"})
			return
		}
		node, err := s.nodeMgr.UpdateNode(r.Context(), nodeName, payload.toConfig())
		if err != nil {
			s.respondNodeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"node": node, "message": "节点已更新，请点击重载使配置生效", "need_reload": true})
	case http.MethodDelete:
		if err := s.nodeMgr.DeleteNode(r.Context(), nodeName); err != nil {
			s.respondNodeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"message": "节点已删除，请点击重载使配置生效", "need_reload": true})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
	}
}

// handleReload triggers a configuration reload.
func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	if !s.ensureNodeManager(w) {
		return
	}

	status, started, err := s.startAsyncReload("manual")
	if err != nil {
		s.respondNodeError(w, err)
		return
	}
	writeJSON(w, map[string]any{
		"message":       reloadStartMessage(started, status),
		"started":       started,
		"reload_status": status,
	})
}

func reloadStartMessage(started bool, status reloadStatus) string {
	if started {
		return "重载已在后台启动"
	}
	if status.Pending {
		return "已有重载在运行，本次请求已排队"
	}
	return "已有重载在运行"
}

func (s *Server) handleReloadStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	writeJSON(w, s.currentReloadStatus())
}

func (s *Server) handleFreeProxyRefreshStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	writeJSON(w, s.currentFreeProxyRefreshStatus())
}

func (s *Server) handleFreeProxyRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	status, started, err := s.startFreeProxyRefresh("manual")
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, map[string]any{"error": err.Error(), "code": "free_proxy_refresh_unavailable"})
		return
	}
	writeJSON(w, map[string]any{
		"message": freeProxyRefreshMessage(started, status),
		"started": started,
		"status":  status,
	})
}

func freeProxyRefreshMessage(started bool, status freeProxyRefreshStatus) string {
	if started {
		return "免费源刷新已启动"
	}
	if status.Pending {
		return "已有免费源刷新在运行，新刷新已排队"
	}
	switch status.State {
	case "disabled":
		return "免费源缓存未启用"
	case "idle":
		if status.TotalSources == 0 {
			return "暂无免费源可刷新"
		}
		if status.EnabledSources == 0 {
			return "没有已启用的免费源"
		}
	}
	return "已有免费源刷新在运行"
}

func (s *Server) ensureNodeManager(w http.ResponseWriter) bool {
	if s.nodeMgr == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, map[string]any{"error": "节点管理未启用", "code": "node_manager_disabled"})
		return false
	}
	return true
}

func (s *Server) respondNodeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	code := "node_error"
	switch {
	case errors.Is(err, ErrNodeNotFound):
		status = http.StatusNotFound
		code = "node_not_found"
	case errors.Is(err, ErrNodeConflict), errors.Is(err, ErrInvalidNode):
		status = http.StatusBadRequest
		if errors.Is(err, ErrNodeConflict) {
			code = "node_conflict"
		} else {
			code = "invalid_node"
		}
	}
	w.WriteHeader(status)
	writeJSON(w, map[string]any{"error": err.Error(), "code": code})
}

func (s *Server) trafficAPIURL() string {
	listen := "127.0.0.1:9092"
	s.cfgMu.RLock()
	if s.cfgSrc != nil && strings.TrimSpace(s.cfgSrc.Management.ClashAPIListen) != "" {
		listen = strings.TrimSpace(s.cfgSrc.Management.ClashAPIListen)
	}
	s.cfgMu.RUnlock()
	if strings.HasPrefix(listen, "http://") || strings.HasPrefix(listen, "https://") {
		return strings.TrimRight(listen, "/") + "/traffic"
	}
	return "http://" + strings.TrimRight(listen, "/") + "/traffic"
}

func (s *Server) streamUnavailableTraffic(r *http.Request, w http.ResponseWriter, flusher http.Flusher) {
	writeUnavailable := func() {
		fmt.Fprintf(w, "data: {\"up\":0,\"down\":0,\"status\":\"unavailable\"}\n\n")
		flusher.Flush()
	}
	writeUnavailable()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			writeUnavailable()
		}
	}
}

// handleTraffic streams real-time traffic from sing-box Clash API as SSE.
// Clash API /traffic returns newline-delimited JSON; we convert to SSE for browser EventSource.
func (s *Server) handleTraffic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}

	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]any{"error": "SSE not supported", "code": "sse_not_supported"})
		return
	}

	// Connect to sing-box Clash API. If the Clash API is not ready, keep the
	// SSE stream alive with zero traffic samples so the WebUI chart can render
	// without noisy browser-side EventSource failures.
	client := &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 1200 * time.Millisecond}).DialContext,
		ResponseHeaderTimeout: 1200 * time.Millisecond,
	}}
	upstreamReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, s.trafficAPIURL(), nil)
	if err != nil {
		s.streamUnavailableTraffic(r, w, flusher)
		return
	}
	resp, err := client.Do(upstreamReq)
	if err != nil {
		s.streamUnavailableTraffic(r, w, flusher)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.streamUnavailableTraffic(r, w, flusher)
		return
	}

	// Read NDJSON lines from Clash API and forward as SSE
	buf := make([]byte, 4096)
	for {
		select {
		case <-r.Context().Done():
			return
		default:
		}
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			// Each chunk may contain one or more JSON lines; forward as-is in SSE data frames
			lines := strings.Split(strings.TrimSpace(string(buf[:n])), "\n")
			for _, line := range lines {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				fmt.Fprintf(w, "data: %s\n\n", line)
			}
			flusher.Flush()
		}
		if readErr != nil {
			return
		}
	}
}

// handleLogs returns recent console log content from the in-memory ring buffer.
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	content := SharedLogBuffer.Content()
	if rawLines := strings.TrimSpace(r.URL.Query().Get("lines")); rawLines != "" {
		lines, err := strconv.Atoi(rawLines)
		if err != nil || lines <= 0 {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "invalid lines", "code": "invalid_lines"})
			return
		}
		const maxLogLines = 2000
		if lines > maxLogLines {
			lines = maxLogLines
		}
		content = tailLogLines(content, lines)
	}
	content = redactSensitiveLogContent(content)
	writeJSON(w, map[string]any{"logs": content})
}

func tailLogLines(content string, maxLines int) string {
	if maxLines <= 0 || content == "" {
		return ""
	}
	hasTrailingNewline := strings.HasSuffix(content, "\n")
	trimmed := strings.TrimRight(content, "\n")
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) <= maxLines {
		return content
	}
	out := strings.Join(lines[len(lines)-maxLines:], "\n")
	if hasTrailingNewline {
		out += "\n"
	}
	return out
}

var (
	logURLUserInfoPattern     = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^\s/@:]+):([^\s/@]+)@`)
	logBareUserInfoPattern    = regexp.MustCompile(`\b([^\s/@:]+):([^\s/@]+)@((?:127\.0\.0\.1|localhost|\[[^\]]+\]|[A-Za-z0-9.-]+)(?::\d+)?)`)
	logJSONSecretFieldPattern = regexp.MustCompile(`(?i)("(?:password|token|session_token|authorization)"\s*:\s*")[^"]*(")`)
	logYAMLSecretFieldPattern = regexp.MustCompile(`(?im)^(\s*(?:password|token|session_token|authorization)\s*:\s*).+$`)
)

func redactSensitiveLogContent(content string) string {
	if content == "" {
		return ""
	}
	content = logURLUserInfoPattern.ReplaceAllString(content, `$1***:***@`)
	content = logBareUserInfoPattern.ReplaceAllString(content, `***:***@$3`)
	content = logJSONSecretFieldPattern.ReplaceAllString(content, `${1}***$2`)
	content = logYAMLSecretFieldPattern.ReplaceAllString(content, `${1}***`)
	return content
}

// Session management functions

// generateSessionToken creates a cryptographically secure random token.
func (s *Server) generateSessionToken() (string, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", fmt.Errorf("failed to generate session token: %w", err)
	}
	return hex.EncodeToString(tokenBytes), nil
}

// createSession creates a new session with expiration and persists it.
func (s *Server) createSession() (*Session, error) {
	token, err := s.generateSessionToken()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	session := &Session{
		Token:     token,
		CreatedAt: now,
		ExpiresAt: now.Add(s.sessionTTL),
	}

	s.sessionMu.Lock()
	s.sessions[token] = session
	s.persistSessionsLocked()
	s.sessionMu.Unlock()

	return session, nil
}

// validateSession checks if a session token is valid and not expired.
func (s *Server) validateSession(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	session, exists := s.sessions[token]
	if !exists {
		return false
	}
	if time.Now().After(session.ExpiresAt) {
		delete(s.sessions, token)
		s.persistSessionsLocked()
		return false
	}
	return true
}

// cleanupExpiredSessions periodically removes expired sessions.
func (s *Server) cleanupExpiredSessions() {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for range ticker.C {
		now := time.Now()
		s.sessionMu.Lock()
		changed := false
		for token, session := range s.sessions {
			if now.After(session.ExpiresAt) {
				delete(s.sessions, token)
				changed = true
			}
		}
		if changed {
			s.persistSessionsLocked()
		}
		s.sessionMu.Unlock()
	}
}

func (s *Server) sessionStorePath() string {
	// Intentionally lock-free: path is written under cfgMu, read as a plain string.
	// Never take cfgMu here — callers may already hold sessionMu.
	if s != nil && strings.TrimSpace(s.sessionPath) != "" {
		return s.sessionPath
	}
	return ".sessions.json"
}

func (s *Server) updateSessionStorePathLocked() {
	// Caller must hold cfgMu.
	if s == nil || s.cfgSrc == nil {
		return
	}
	if p := strings.TrimSpace(s.cfgSrc.FilePath()); p != "" {
		s.sessionPath = filepath.Join(filepath.Dir(p), ".sessions.json")
	}
}

type sessionDiskFile struct {
	Sessions []Session `json:"sessions"`
}

func (s *Server) loadSessionsFromDisk() {
	path := s.sessionStorePath()
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var file sessionDiskFile
	if err := json.Unmarshal(data, &file); err != nil {
		if s.logger != nil {
			s.logger.Printf("session store load failed: %v", err)
		}
		return
	}
	now := time.Now()
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	for i := range file.Sessions {
		sess := file.Sessions[i]
		if strings.TrimSpace(sess.Token) == "" || now.After(sess.ExpiresAt) {
			continue
		}
		s.sessions[sess.Token] = &Session{
			Token:     sess.Token,
			CreatedAt: sess.CreatedAt,
			ExpiresAt: sess.ExpiresAt,
		}
	}
}

// persistSessionsLocked writes sessions to disk. Caller must hold sessionMu.
func (s *Server) persistSessionsLocked() {
	path := s.sessionStorePath()
	file := sessionDiskFile{Sessions: make([]Session, 0, len(s.sessions))}
	now := time.Now()
	for _, sess := range s.sessions {
		if sess == nil || now.After(sess.ExpiresAt) {
			continue
		}
		file.Sessions = append(file.Sessions, *sess)
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(path, data, 0o600)
}

// handleAuthPassword returns the current management password for local admin use.
// GET only; requires admin session/API key. Intended for local operators who forget
// the password stored in config.yaml.
func (s *Server) handleAuthPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
		return
	}
	s.cfgMu.RLock()
	pass := ""
	if s.cfgSrc != nil {
		pass = s.cfgSrc.Management.Password
	}
	if pass == "" {
		pass = s.cfg.Password
	}
	s.cfgMu.RUnlock()
	writeJSON(w, map[string]any{
		"password_set": strings.TrimSpace(pass) != "",
		"password":     pass,
	})
}

func redactAPIKeys(keys []config.APIKeyConfig) []map[string]any {
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{
			"name":    k.Name,
			"role":    k.Role,
			"enabled": k.EnabledValue(),
			// never return raw key material over the settings API
			"key_set": strings.TrimSpace(k.Key) != "",
			"hint":    maskAPIKeyHint(k.Key),
		})
	}
	return out
}

// maskAPIKeyHint shows a short prefix/suffix for UI display without full secret.
func maskAPIKeyHint(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if len(key) <= 12 {
		return strings.Repeat("•", len(key))
	}
	return key[:8] + strings.Repeat("•", 8) + key[len(key)-4:]
}

// mergeAPIKeys applies an incoming settings PUT list against currently stored
// keys. Entries with an empty Key keep the previous secret matched by name
// (so a GET→edit→PUT round-trip of redacted settings does not wipe keys).
// An empty non-nil list clears all keys. nil means "caller error" and is a no-op
// leave-as-is (settings PUT guards against nil before calling).
func mergeAPIKeys(existing, incoming []config.APIKeyConfig) ([]config.APIKeyConfig, error) {
	if incoming == nil {
		return append([]config.APIKeyConfig(nil), existing...), nil
	}
	byName := make(map[string]config.APIKeyConfig, len(existing))
	for _, k := range existing {
		name := strings.TrimSpace(k.Name)
		if name == "" {
			continue
		}
		byName[name] = k
	}
	out := make([]config.APIKeyConfig, 0, len(incoming))
	seenNames := make(map[string]struct{}, len(incoming))
	for i, raw := range incoming {
		name := strings.TrimSpace(raw.Name)
		key := strings.TrimSpace(raw.Key)
		role := strings.ToLower(strings.TrimSpace(raw.Role))
		if role == "" {
			role = "read"
		}
		if role != "read" && role != "admin" {
			return nil, fmt.Errorf("management.api_keys[%d]: invalid role %q", i, raw.Role)
		}
		if name == "" {
			if key == "" {
				// Skip fully blank slots.
				continue
			}
			name = fmt.Sprintf("key-%d", i+1)
		}
		if _, dup := seenNames[name]; dup {
			return nil, fmt.Errorf("management.api_keys: duplicate name %q", name)
		}
		seenNames[name] = struct{}{}
		if key == "" {
			prev, ok := byName[name]
			if !ok || strings.TrimSpace(prev.Key) == "" {
				return nil, fmt.Errorf("management.api_keys[%d]: key required for new entry %q", i, name)
			}
			key = prev.Key
		}
		out = append(out, config.APIKeyConfig{
			Name:    name,
			Key:     key,
			Role:    role,
			Enabled: raw.Enabled,
		})
	}
	return out, nil
}

// secureCompareStrings performs constant-time string comparison to prevent timing attacks.
// Length is padded so mismatched lengths do not short-circuit before ConstantTimeCompare.
func secureCompareStrings(a, b string) bool {
	ab := []byte(a)
	bb := []byte(b)
	n := len(ab)
	if len(bb) > n {
		n = len(bb)
	}
	if n == 0 {
		return true
	}
	ap := make([]byte, n)
	bp := make([]byte, n)
	copy(ap, ab)
	copy(bp, bb)
	// Include length equality in the constant-time result.
	sameLen := subtle.ConstantTimeEq(int32(len(ab)), int32(len(bb)))
	return subtle.ConstantTimeCompare(ap, bp)&sameLen == 1
}
