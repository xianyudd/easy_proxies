package config

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"easy_proxies/internal/nodesource"

	"gopkg.in/yaml.v3"
)

// Config describes the high level settings for the proxy pool server.
type Config struct {
	Mode                   string                    `yaml:"mode"`
	Listener               ListenerConfig            `yaml:"listener"`
	MultiPort              MultiPortConfig           `yaml:"multi_port"`
	AndroidProxy           AndroidProxyConfig        `yaml:"android_proxy"`
	Pool                   PoolConfig                `yaml:"pool"`
	Management             ManagementConfig          `yaml:"management"`
	SubscriptionRefresh    SubscriptionRefreshConfig `yaml:"subscription_refresh"`
	QualityCheck           QualityCheckConfig        `yaml:"quality_check"`
	GeoIP                  GeoIPConfig               `yaml:"geoip"`
	Log                    LogConfig                 `yaml:"log"`
	Nodes                  []NodeConfig              `yaml:"nodes"`
	InlineNodes            []NodeConfig              `yaml:"-"`
	LocalSources           []LocalSource             `yaml:"local_sources,omitempty"`
	LocalSourcesRevision   int                       `yaml:"local_sources_revision,omitempty"`
	LocalSourcesDraft      *LocalSourcesDraft        `yaml:"local_sources_draft,omitempty"`
	FreeProxySources       []nodesource.SourceConfig `yaml:"free_proxy_sources"`
	FreeProxyMaxNodes      int                       `yaml:"free_proxy_max_nodes"`
	FreeProxyFilter        nodesource.FilterConfig   `yaml:"free_proxy_filter"`
	FreeProxyCache         FreeProxyCacheConfig      `yaml:"free_proxy_cache"`
	FreeProxyPromote       FreeProxyPromoteConfig    `yaml:"free_proxy_promote"`
	ManualRegionOverrides  map[string]string         `yaml:"manual_region_overrides"`
	NodesFile              string                    `yaml:"nodes_file"`    // 节点文件路径，每行一个 URI
	Subscriptions          []string                  `yaml:"subscriptions"` // 订阅链接列表
	ExternalIP             string                    `yaml:"external_ip"`   // 外部 IP 地址，用于导出时替换 0.0.0.0
	LogLevel               string                    `yaml:"log_level"`
	SkipCertVerify         bool                      `yaml:"skip_cert_verify"`          // 全局跳过 SSL 证书验证
	UpstreamProxy          string                    `yaml:"upstream_proxy"`            // Optional SOCKS/HTTP proxy used as sing-box outbound detour
	UpstreamProxyFallback  string                    `yaml:"upstream_proxy_fallback"`   // Optional fallback when primary upstream is unhealthy
	UpstreamProxyBypass    UpstreamProxyBypassConfig `yaml:"upstream_proxy_bypass"`     // Protocols that should bypass upstream_proxy detour
	FreeProxyDownloadProxy string                    `yaml:"free_proxy_download_proxy"` // HTTP/SOCKS5 proxy for downloading free proxy sources; falls back to HTTPS_PROXY env

	runtimeSourcesOnly bool   `yaml:"-"`
	filePath           string `yaml:"-"` // 配置文件路径，用于保存
}

// UpstreamProxyBypassConfig controls which node types should dial directly even when upstream_proxy is set.
type UpstreamProxyBypassConfig struct {
	Protocols []string `yaml:"protocols" json:"protocols"`
}

// LogConfig controls log output and rotation.
type LogConfig struct {
	Output     string `yaml:"output"`      // 日志输出: "stdout", "file", 默认 "stdout"
	File       string `yaml:"file"`        // 日志文件路径，默认 "logs/easy_proxies.log"
	MaxSize    int    `yaml:"max_size"`    // 单个日志文件最大 MB，默认 50
	MaxBackups int    `yaml:"max_backups"` // 保留旧日志文件个数，默认 3
	MaxAge     int    `yaml:"max_age"`     // 保留旧日志文件天数，默认 7
	Compress   bool   `yaml:"compress"`    // 是否压缩旧日志，默认 false
}

// GeoIPConfig controls GeoIP-based region routing.
type GeoIPConfig struct {
	Enabled            bool          `yaml:"enabled"`              // 是否启用 GeoIP 地域分区
	DatabasePath       string        `yaml:"database_path"`        // GeoLite2-Country.mmdb 文件路径
	Listen             string        `yaml:"listen"`               // GeoIP 路由监听地址，默认使用 listener 配置
	Port               uint16        `yaml:"port"`                 // GeoIP 路由监听端口，默认 1221
	AutoUpdateEnabled  bool          `yaml:"auto_update_enabled"`  // 是否启用自动更新数据库
	AutoUpdateInterval time.Duration `yaml:"auto_update_interval"` // 自动更新间隔，默认 24 小时
}

// ListenerConfig defines how the HTTP/SOCKS5 mixed proxy should listen for clients.
type ListenerConfig struct {
	Address  string `yaml:"address"`
	Port     uint16 `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// PoolConfig configures scheduling + failure handling.
type PoolConfig struct {
	Mode              string        `yaml:"mode"`
	FailureThreshold  int           `yaml:"failure_threshold"`
	BlacklistDuration time.Duration `yaml:"blacklist_duration"`
	// MultiportFailureThreshold applies to single-member multi-port pools only.
	// 0 means inherit FailureThreshold.
	MultiportFailureThreshold int `yaml:"multiport_failure_threshold"`
	// MultiportBlacklistDuration applies to single-member multi-port pools only.
	// Zero means use the normalized multiport default (shorter than global 24h).
	// Set equal to blacklist_duration if you want identical behavior.
	MultiportBlacklistDuration time.Duration `yaml:"multiport_blacklist_duration"`
}

// EffectiveMultiportFailureThreshold returns the failure threshold for multi-port mini-pools.
func (p PoolConfig) EffectiveMultiportFailureThreshold() int {
	if p.MultiportFailureThreshold > 0 {
		return p.MultiportFailureThreshold
	}
	if p.FailureThreshold > 0 {
		return p.FailureThreshold
	}
	return 3
}

// EffectiveMultiportBlacklistDuration returns the blacklist duration for multi-port mini-pools.
func (p PoolConfig) EffectiveMultiportBlacklistDuration() time.Duration {
	if p.MultiportBlacklistDuration > 0 {
		return p.MultiportBlacklistDuration
	}
	// Safer default than 24h: multiport is a single-node entry; long bans kill dedicated ports.
	return 10 * time.Minute
}

// MultiPortConfig defines address/credential defaults for multi-port mode.
type MultiPortConfig struct {
	Address  string `yaml:"address"`
	BasePort uint16 `yaml:"base_port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// AndroidProxyConfig defines unauthenticated, country-specific HTTP proxy ports for Android global proxy.
type AndroidProxyConfig struct {
	Enabled     bool              `yaml:"enabled"`
	Listen      string            `yaml:"listen"`
	BasePort    uint16            `yaml:"base_port"`
	RegionPorts map[string]uint16 `yaml:"region_ports"`
}

// APIKeyConfig is a long-lived management API credential with a role.
// role: "read" (fetch/list) or "admin" (full management).
type APIKeyConfig struct {
	Name    string `yaml:"name" json:"name"`
	Key     string `yaml:"key" json:"key"`
	Role    string `yaml:"role" json:"role"` // read | admin
	Enabled *bool  `yaml:"enabled" json:"enabled,omitempty"`
}

// EnabledValue returns whether the key is active. Default true when unset.
func (k APIKeyConfig) EnabledValue() bool {
	if k.Enabled == nil {
		return true
	}
	return *k.Enabled
}

// ManagementConfig controls the monitoring HTTP endpoint.
type ManagementConfig struct {
	Enabled        *bool          `yaml:"enabled"`
	Listen         string         `yaml:"listen"`
	ProbeTarget    string         `yaml:"probe_target"`
	Password       string         `yaml:"password"`         // WebUI 访问密码，为空则不需要密码
	ClashAPIListen string         `yaml:"clash_api_listen"` // sing-box Clash API 监听地址
	APIKeys        []APIKeyConfig `yaml:"api_keys"`         // 外部调用长期密钥；有启用项时未鉴权请求一律 401
	CORSOrigins    []string       `yaml:"cors_origins"`     // 非空时启用 CORS；空=不发 CORS 头
	// ProbeConcurrency 限制健康检查同时发起的拨号数；0=自动（按 CPU 推导并封顶）。
	// 所有节点共用一条上游 relay 时，过高的并发会打满 relay 选中的出站。
	ProbeConcurrency int `yaml:"probe_concurrency"`
}

// SubscriptionRefreshConfig controls subscription auto-refresh and reload settings.
type SubscriptionRefreshConfig struct {
	Enabled            bool          `yaml:"enabled"`              // 是否启用定时刷新
	Interval           time.Duration `yaml:"interval"`             // 刷新间隔，默认 1 小时
	Timeout            time.Duration `yaml:"timeout"`              // 获取订阅的超时时间
	HealthCheckTimeout time.Duration `yaml:"health_check_timeout"` // 新节点健康检查超时
	DrainTimeout       time.Duration `yaml:"drain_timeout"`        // 旧实例排空超时时间
	MinAvailableNodes  int           `yaml:"min_available_nodes"`  // 最少可用节点数，低于此值不切换
	FetchConcurrency   int           `yaml:"fetch_concurrency"`    // 订阅抓取并发数，默认 16，最大 32
}

const (
	DefaultFreeProxyCacheWorkers = 8
	MaxFreeProxyCacheWorkers     = 32
)

const (
	DefaultQualityCheckInterval  = 24 * time.Hour
	MinQualityCheckInterval      = time.Hour
	DefaultQualityCheckRegion    = "all"
	DefaultQualityCheckCount     = 500
	MaxQualityCheckCount         = 500
	DefaultCloudflareTimeout     = 5 * time.Second
	MinCloudflareTimeout         = 1500 * time.Millisecond
	MaxCloudflareTimeout         = 15 * time.Second
	DefaultCloudflareConcurrency = 24
	MaxCloudflareConcurrency     = 80
)

// FreeProxyCacheConfig controls cache-first loading for remote free-proxy sources.
type FreeProxyCacheConfig struct {
	Enabled        *bool         `yaml:"enabled" json:"enabled"`
	Path           string        `yaml:"path" json:"path"`
	RefreshOnStart *bool         `yaml:"refresh_on_start" json:"refresh_on_start"`
	AutoReload     *bool         `yaml:"auto_reload" json:"auto_reload"`
	Workers        int           `yaml:"workers" json:"workers"`
	MaxAge         time.Duration `yaml:"max_age" json:"max_age"`
}

func (f FreeProxyCacheConfig) EnabledValue() bool {
	return f.Enabled == nil || *f.Enabled
}

func (f FreeProxyCacheConfig) RefreshOnStartValue() bool {
	return f.RefreshOnStart == nil || *f.RefreshOnStart
}

func (f FreeProxyCacheConfig) AutoReloadValue() bool {
	return f.AutoReload == nil || *f.AutoReload
}

func (f FreeProxyCacheConfig) Normalized(configPath string, hasSources bool) FreeProxyCacheConfig {
	if f.Enabled == nil {
		enabled := hasSources
		f.Enabled = &enabled
	}
	if f.RefreshOnStart == nil {
		refresh := true
		f.RefreshOnStart = &refresh
	}
	if f.AutoReload == nil {
		autoReload := true
		f.AutoReload = &autoReload
	}
	if f.Workers <= 0 {
		f.Workers = DefaultFreeProxyCacheWorkers
	}
	if f.Workers > MaxFreeProxyCacheWorkers {
		f.Workers = MaxFreeProxyCacheWorkers
	}
	if f.MaxAge <= 0 {
		f.MaxAge = 6 * time.Hour
	}
	if strings.TrimSpace(f.Path) == "" && configPath != "" {
		f.Path = filepath.Join(filepath.Dir(configPath), ".cache", "free-proxies.txt")
	}
	return f
}

// Free-proxy promote defaults.
const (
	DefaultFreeProxyPromoteInterval            = time.Hour
	MinFreeProxyPromoteInterval                = 30 * time.Second
	DefaultFreeProxyPromoteBatchSize           = 2
	MaxFreeProxyPromoteBatchSize               = 20
	DefaultFreeProxyPromoteMaxPromoted         = 20
	MaxFreeProxyPromoteMaxPromoted             = 200
	DefaultFreeProxyPromoteMaxLatencyMS        = 800
	DefaultFreeProxyPromoteMinSuccess          = int64(1)
	DefaultFreeProxyPromoteMinCFScore          = 60
	DefaultFreeProxyPromoteNamePrefix          = "free-promoted-"
	DefaultFreeProxyPromoteMaxFailureCount     = 1
	DefaultFreeProxyPromoteRecentSuccessWithin = 30 * time.Minute
	DefaultFreeProxyPromoteFailedCooldown      = 6 * time.Hour
)

// FreeProxyPromoteConfig controls automatic promotion of healthy free_proxy
// nodes into dedicated multi-port listeners.
type FreeProxyPromoteConfig struct {
	Enabled             bool          `yaml:"enabled" json:"enabled"`
	Interval            time.Duration `yaml:"interval" json:"interval"`
	BatchSize           int           `yaml:"batch_size" json:"batch_size"`
	MaxPromoted         int           `yaml:"max_promoted" json:"max_promoted"`
	MaxLatencyMS        int64         `yaml:"max_latency_ms" json:"max_latency_ms"`
	MinSuccessCount     int64         `yaml:"min_success_count" json:"min_success_count"`
	MaxFailureCount     int           `yaml:"max_failure_count" json:"max_failure_count"`
	RecentSuccessWithin time.Duration `yaml:"require_recent_success_within" json:"require_recent_success_within"`
	FailedCooldown      time.Duration `yaml:"failed_cooldown" json:"failed_cooldown"`
	PostValidate        *bool         `yaml:"post_validate" json:"post_validate"`
	RequireCloudflare   bool          `yaml:"require_cloudflare" json:"require_cloudflare"`
	MinCloudflareScore  int           `yaml:"min_cloudflare_score" json:"min_cloudflare_score"`
	DemoteOnFail        *bool         `yaml:"demote_on_fail" json:"demote_on_fail"`
	NamePrefix          string        `yaml:"name_prefix" json:"name_prefix"`
}

// DemoteOnFailValue returns whether failed promoted nodes should be removed.
// Defaults to true when unset.
func (f FreeProxyPromoteConfig) DemoteOnFailValue() bool {
	if f.DemoteOnFail == nil {
		return true
	}
	return *f.DemoteOnFail
}

// PostValidateValue returns whether promoted listeners should get a basic
// post-reload validation even when Cloudflare score is not required.
// Defaults to true when unset.
func (f FreeProxyPromoteConfig) PostValidateValue() bool {
	if f.PostValidate == nil {
		return true
	}
	return *f.PostValidate
}

// Normalized applies defaults and clamps for free-proxy promotion.
func (f FreeProxyPromoteConfig) Normalized() FreeProxyPromoteConfig {
	if f.Interval <= 0 {
		f.Interval = DefaultFreeProxyPromoteInterval
	}
	if f.Interval < MinFreeProxyPromoteInterval {
		f.Interval = MinFreeProxyPromoteInterval
	}
	if f.BatchSize <= 0 {
		f.BatchSize = DefaultFreeProxyPromoteBatchSize
	}
	if f.BatchSize > MaxFreeProxyPromoteBatchSize {
		f.BatchSize = MaxFreeProxyPromoteBatchSize
	}
	if f.MaxPromoted <= 0 {
		f.MaxPromoted = DefaultFreeProxyPromoteMaxPromoted
	}
	if f.MaxPromoted > MaxFreeProxyPromoteMaxPromoted {
		f.MaxPromoted = MaxFreeProxyPromoteMaxPromoted
	}
	if f.MaxLatencyMS <= 0 {
		f.MaxLatencyMS = DefaultFreeProxyPromoteMaxLatencyMS
	}
	if f.MinSuccessCount < 0 {
		f.MinSuccessCount = 0
	} else if f.MinSuccessCount == 0 {
		f.MinSuccessCount = DefaultFreeProxyPromoteMinSuccess
	}
	if f.MaxFailureCount == 0 {
		f.MaxFailureCount = DefaultFreeProxyPromoteMaxFailureCount
	}
	if f.RecentSuccessWithin == 0 {
		f.RecentSuccessWithin = DefaultFreeProxyPromoteRecentSuccessWithin
	}
	if f.FailedCooldown == 0 {
		f.FailedCooldown = DefaultFreeProxyPromoteFailedCooldown
	}
	if f.MinCloudflareScore < 0 {
		f.MinCloudflareScore = 0
	} else if f.MinCloudflareScore == 0 {
		f.MinCloudflareScore = DefaultFreeProxyPromoteMinCFScore
	}
	f.NamePrefix = strings.TrimSpace(f.NamePrefix)
	if f.NamePrefix == "" {
		f.NamePrefix = DefaultFreeProxyPromoteNamePrefix
	}
	if f.DemoteOnFail == nil {
		v := true
		f.DemoteOnFail = &v
	}
	if f.PostValidate == nil {
		v := true
		f.PostValidate = &v
	}
	return f
}

// QualityCheckConfig controls scheduled node quality checks.
type QualityCheckConfig struct {
	Enabled               bool          `yaml:"enabled"`                // 是否启用节点质量定时检测
	Interval              time.Duration `yaml:"interval"`               // 检测间隔，默认 24 小时
	Region                string        `yaml:"region"`                 // 检测地区范围，默认 all
	Count                 int           `yaml:"count"`                  // 单次检测数量，默认 500
	IncludeUnavailable    bool          `yaml:"include_unavailable"`    // 是否包含不可用节点，默认 true
	RetryFailed           bool          `yaml:"retry_failed"`           // 是否优先重试失败节点，默认 false
	CloudflareTimeout     time.Duration `yaml:"cloudflare_timeout"`     // Cloudflare 单节点检测超时
	CloudflareConcurrency int           `yaml:"cloudflare_concurrency"` // Cloudflare 检测并发
}

func (q QualityCheckConfig) Normalized() QualityCheckConfig {
	if q == (QualityCheckConfig{}) {
		q.IncludeUnavailable = true
	}
	if q.Interval <= 0 {
		q.Interval = DefaultQualityCheckInterval
	}
	if q.Interval < MinQualityCheckInterval {
		q.Interval = MinQualityCheckInterval
	}
	q.Region = strings.ToLower(strings.TrimSpace(q.Region))
	if q.Region == "" {
		q.Region = DefaultQualityCheckRegion
	}
	if q.Count <= 0 {
		q.Count = DefaultQualityCheckCount
	}
	if q.Count > MaxQualityCheckCount {
		q.Count = MaxQualityCheckCount
	}
	if q.CloudflareTimeout <= 0 {
		q.CloudflareTimeout = DefaultCloudflareTimeout
	}
	if q.CloudflareTimeout < MinCloudflareTimeout {
		q.CloudflareTimeout = MinCloudflareTimeout
	}
	if q.CloudflareTimeout > MaxCloudflareTimeout {
		q.CloudflareTimeout = MaxCloudflareTimeout
	}
	if q.CloudflareConcurrency <= 0 {
		q.CloudflareConcurrency = DefaultCloudflareConcurrency
	}
	if q.CloudflareConcurrency > MaxCloudflareConcurrency {
		q.CloudflareConcurrency = MaxCloudflareConcurrency
	}
	return q
}

// NodeSource indicates where a node configuration originated from.
type NodeSource string

const (
	NodeSourceInline       NodeSource = "inline"       // Defined directly in config.yaml nodes array
	NodeSourceFile         NodeSource = "nodes_file"   // Loaded from external nodes file
	NodeSourceSubscription NodeSource = "subscription" // Fetched from subscription URL
	NodeSourceFreeProxy    NodeSource = "free_proxy"   // Loaded from configured free proxy source
)

const (
	defaultSubscriptionFetchConcurrency = 16
	maxSubscriptionFetchConcurrency     = 32
	maxSubscriptionBodySize             = 10 * 1024 * 1024
)

// SubscriptionFetchStats describes a subscription loading attempt.
type SubscriptionFetchStats struct {
	RequestedURLs int
	UniqueURLs    int
	Successful    int
	Failed        int
	Empty         int
	Nodes         int
	DedupedURLs   int
	DedupedNodes  int
	LastError     error
}

// SubscriptionFetchOptions controls concurrent subscription loading.
type SubscriptionFetchOptions struct {
	Timeout     time.Duration
	Concurrency int
	Client      *http.Client
	Loggerf     func(format string, args ...any)
}

// NodeConfig describes a single upstream proxy endpoint expressed as URI.
type NodeConfig struct {
	Name             string           `yaml:"name" json:"name"`
	URI              string           `yaml:"uri" json:"uri"`
	Port             uint16           `yaml:"port,omitempty" json:"port,omitempty"`
	Username         string           `yaml:"username,omitempty" json:"username,omitempty"`
	Password         string           `yaml:"password,omitempty" json:"password,omitempty"`
	Source           NodeSource       `yaml:"-" json:"source,omitempty"` // Runtime only, not persisted
	SubscriptionName string           `yaml:"-" json:"subscription_name,omitempty"`
	SubscriptionID   string           `yaml:"-" json:"-"`
	LocalSources     []LocalSourceRef `yaml:"-" json:"local_sources,omitempty"`
	// Origins retain raw non-local memberships when one runtime exit is shared.
	// Entries are flat (their own Origins/LocalSources are nil), never serialized.
	Origins []NodeConfig `yaml:"-" json:"-"`
}

// NodeKey returns a unique identifier for the node based on its URI.
// This is used to preserve port assignments across reloads.
func (n *NodeConfig) NodeKey() string {
	return canonicalNodeURI(n.URI)
}

// Load reads YAML config from disk and applies defaults/validation.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	cfg.filePath = path
	cfg.InlineNodes = append([]NodeConfig(nil), cfg.Nodes...)

	// Resolve local source paths relative to config file directory
	configDir := filepath.Dir(path)
	if cfg.NodesFile != "" && !filepath.IsAbs(cfg.NodesFile) {
		cfg.NodesFile = filepath.Join(configDir, cfg.NodesFile)
	}
	for idx := range cfg.FreeProxySources {
		if cfg.FreeProxySources[idx].File != "" && !filepath.IsAbs(cfg.FreeProxySources[idx].File) {
			cfg.FreeProxySources[idx].File = filepath.Join(configDir, cfg.FreeProxySources[idx].File)
		}
	}
	if cfg.FreeProxyCache.Path != "" && !filepath.IsAbs(cfg.FreeProxyCache.Path) {
		cfg.FreeProxyCache.Path = filepath.Join(configDir, cfg.FreeProxyCache.Path)
	}

	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func hasEnabledFreeProxySource(sources []nodesource.SourceConfig) bool {
	for _, source := range sources {
		if source.EnabledValue() {
			return true
		}
	}
	return false
}

func (c *Config) appendFreeProxyNodes() error {
	if c == nil || len(c.FreeProxySources) == 0 {
		return nil
	}
	if !hasEnabledFreeProxySource(c.FreeProxySources) {
		return nil
	}
	if c.FreeProxyCache.EnabledValue() && strings.TrimSpace(c.FreeProxyCache.Path) != "" {
		// At startup (normalize) skip the live filter probe so sing-box starts
		// immediately; the cache is re-filtered on the first post-start reload.
		return c.appendCachedFreeProxyNodes(c.FreeProxyCache.Path, true)
	}
	return c.appendRemoteFreeProxyNodes()
}

func (c *Config) appendFreeProxyNodesFiltered() error {
	if c == nil || len(c.FreeProxySources) == 0 {
		return nil
	}
	if !hasEnabledFreeProxySource(c.FreeProxySources) {
		return nil
	}
	if c.FreeProxyCache.EnabledValue() && strings.TrimSpace(c.FreeProxyCache.Path) != "" {
		return c.appendCachedFreeProxyNodes(c.FreeProxyCache.Path, false)
	}
	return c.appendRemoteFreeProxyNodes()
}

func (c *Config) appendCachedFreeProxyNodes(path string, skipFilter bool) error {
	cacheSource := nodesource.SourceConfig{
		Name:          "free-proxy-cache",
		File:          path,
		Format:        "txt",
		DefaultScheme: "http",
		MaxNodes:      c.FreeProxyMaxNodes,
		MaxBytes:      256 * 1024 * 1024, // cache file can be large; no network risk
	}
	provider := nodesource.NewProvider(cacheSource)
	sourceNodes, err := provider.LoadLimited(c.FreeProxyMaxNodes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Printf("ℹ️ Free proxy cache %q does not exist yet; skipping remote free sources during startup", path)
			return nil
		}
		log.Printf("⚠️ Failed to load free proxy cache %q: %v (skipping)", path, err)
		return nil
	}
	filter := c.FreeProxyFilter.Normalized()
	if !skipFilter && filter.Enabled && len(sourceNodes) > 0 {
		before := len(sourceNodes)
		sourceNodes = filterFreeProxyCandidates(sourceNodes, filter, "free-proxy-cache", false)
		log.Printf("🔎 Free proxy cache prefilter kept %d/%d nodes (min_tier=%s)", len(sourceNodes), before, filter.MinTier)
	}
	added := c.appendFreeProxyNodeCandidates(sourceNodes, c.FreeProxyMaxNodes)
	if added > 0 {
		log.Printf("✅ Loaded %d/%d nodes from free proxy cache %q", added, len(sourceNodes), path)
	}
	return nil
}

func (c *Config) appendRemoteFreeProxyNodes() error {
	filter := c.FreeProxyFilter.Normalized()
	seen := c.freeProxySeenNodeURIs()

	totalAdded := 0
	for _, source := range c.FreeProxySources {
		if c.FreeProxyMaxNodes > 0 && totalAdded >= c.FreeProxyMaxNodes {
			break
		}
		provider := nodesource.NewProviderWithProxy(source, c.FreeProxyDownloadProxy)
		remaining := 0
		if c.FreeProxyMaxNodes > 0 {
			remaining = c.FreeProxyMaxNodes - totalAdded
			if remaining <= 0 {
				break
			}
			// Fetch enough source entries to still fill the remaining global cap
			// when earlier inline/subscription nodes are de-duplicated out.
			remaining += len(seen)
		}
		sourceNodes, err := provider.LoadLimited(filter.LoadLimit(remaining))
		if err != nil {
			name := strings.TrimSpace(source.Name)
			if name == "" {
				name = firstNonEmptyString(source.File, source.URL, "unnamed")
			}
			log.Printf("⚠️ Failed to load free proxy source %q: %v (skipping)", name, err)
			continue
		}
		if filter.Enabled {
			before := len(sourceNodes)
			sourceNodes = filterFreeProxyCandidates(sourceNodes, filter, source.Name, false)
			if before > 0 {
				log.Printf("🔎 Free proxy source %q prefilter kept %d/%d nodes (min_tier=%s)", source.Name, len(sourceNodes), before, filter.MinTier)
			}
		}
		addedFromSource := c.appendFreeProxyNodeCandidatesWithSeen(sourceNodes, c.FreeProxyMaxNodes-totalAdded, seen)
		totalAdded += addedFromSource
		if addedFromSource > 0 {
			log.Printf("✅ Loaded %d/%d nodes from free proxy source %q", addedFromSource, len(sourceNodes), source.Name)
		}
	}
	return nil
}

func filterFreeProxyCandidates(nodes []nodesource.Node, filter nodesource.FilterConfig, sourceName string, background bool) []nodesource.Node {
	filter = filter.Normalized()
	probeNodes := nodesource.SelectProbeCandidates(nodes, filter.MaxProbeCandidates)
	if len(probeNodes) != len(nodes) {
		scope := "runtime"
		if background {
			scope = "background"
		}
		log.Printf("🔎 Free proxy source %q %s probe budget selected %d/%d candidates (max_probe_candidates=%d)", sourceName, scope, len(probeNodes), len(nodes), filter.MaxProbeCandidates)
	}
	filtered := nodesource.FilterNodes(probeNodes, filter)
	if len(filtered.Accepted) > 0 || nodesource.TierRank(filter.MinTier) <= nodesource.TierRank("http_basic") {
		return filtered.Accepted
	}
	fallbackFilter := filter
	fallbackFilter.MinTier = "http_basic"
	fallback := nodesource.FilterNodes(probeNodes, fallbackFilter)
	if len(fallback.Accepted) > 0 {
		scope := "runtime"
		if background {
			scope = "background"
		}
		log.Printf("🔎 Free proxy source %q %s fallback kept %d/%d probed nodes from %d candidates (min_tier=http_basic, configured_min_tier=%s)", sourceName, scope, len(fallback.Accepted), len(probeNodes), len(nodes), filter.MinTier)
	}
	return fallback.Accepted
}

func (c *Config) freeProxySeenNodeURIs() map[string]struct{} {
	seen := make(map[string]struct{}, len(c.Nodes))
	for _, node := range c.Nodes {
		if key := canonicalNodeURI(node.URI); key != "" {
			seen[key] = struct{}{}
		}
	}
	return seen
}

func (c *Config) appendFreeProxyNodeCandidates(sourceNodes []nodesource.Node, limit int) int {
	return c.appendFreeProxyNodeCandidatesWithSeen(sourceNodes, limit, c.freeProxySeenNodeURIs())
}

func (c *Config) appendFreeProxyNodeCandidatesWithSeen(sourceNodes []nodesource.Node, limit int, seen map[string]struct{}) int {
	if limit <= 0 {
		limit = len(sourceNodes)
	}
	added := 0
	for _, sourceNode := range sourceNodes {
		key := canonicalNodeURI(sourceNode.URI)
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		if added >= limit {
			break
		}
		seen[key] = struct{}{}
		c.Nodes = append(c.Nodes, NodeConfig{
			Name:   sourceNode.Name,
			URI:    strings.TrimSpace(sourceNode.URI),
			Source: NodeSourceFreeProxy,
		})
		added++
	}
	return added
}

func canonicalNodeURI(uri string) string {
	uri = strings.TrimSpace(uri)
	if i := strings.Index(uri, "#"); i >= 0 {
		uri = uri[:i]
	}
	return strings.ToLower(strings.TrimSpace(uri))
}

// RegionOverrideForURI returns a manual region override for the given URI.
func (c *Config) RegionOverrideForURI(uri string) (string, bool) {
	if c == nil || len(c.ManualRegionOverrides) == 0 {
		return "", false
	}
	key := canonicalNodeURI(uri)
	if key == "" {
		return "", false
	}
	region, ok := c.ManualRegionOverrides[key]
	region = strings.ToLower(strings.TrimSpace(region))
	if !ok || region == "" {
		return "", false
	}
	return region, true
}

// SetRegionOverride stores a manual region override keyed by canonical URI.
func (c *Config) SetRegionOverride(uri, region string) {
	if c == nil {
		return
	}
	key := canonicalNodeURI(uri)
	region = strings.ToLower(strings.TrimSpace(region))
	if key == "" || region == "" {
		return
	}
	if c.ManualRegionOverrides == nil {
		c.ManualRegionOverrides = make(map[string]string)
	}
	c.ManualRegionOverrides[key] = region
}

// RemoveRegionOverride removes a manual region override keyed by canonical URI.
func (c *Config) RemoveRegionOverride(uri string) bool {
	if c == nil || len(c.ManualRegionOverrides) == 0 {
		return false
	}
	key := canonicalNodeURI(uri)
	if key == "" {
		return false
	}
	if _, ok := c.ManualRegionOverrides[key]; !ok {
		return false
	}
	delete(c.ManualRegionOverrides, key)
	if len(c.ManualRegionOverrides) == 0 {
		c.ManualRegionOverrides = nil
	}
	return true
}

// ExtractNodeName extracts a human-readable name from a proxy URI.
// For standard URIs (vless://, ss://, trojan://), it extracts from the URL fragment (#name).
// For vmess:// URIs, it base64-decodes the payload and extracts the "ps" field.
func ExtractNodeName(uri string) string {
	uri = strings.TrimSpace(uri)

	// Handle vmess:// specially - it's base64-encoded JSON, not a standard URL
	if strings.HasPrefix(uri, "vmess://") {
		payload := strings.TrimPrefix(uri, "vmess://")
		// Remove any fragment that might be appended
		if idx := strings.Index(payload, "#"); idx != -1 {
			payload = payload[:idx]
		}
		payload = strings.TrimSpace(payload)
		// Try standard base64 first, then raw/URL-safe variants
		var decoded []byte
		var err error
		decoded, err = base64.StdEncoding.DecodeString(payload)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(payload)
		}
		if err != nil {
			decoded, err = base64.RawURLEncoding.DecodeString(payload)
		}
		if err == nil {
			var vmess struct {
				PS string `json:"ps"`
			}
			if json.Unmarshal(decoded, &vmess) == nil && vmess.PS != "" {
				return strings.TrimSpace(vmess.PS)
			}
		}
		// Some Clash exports and lightweight subscriptions use a URL-like
		// vmess://uuid@host:port#name form instead of base64 JSON. Fall through
		// to the generic fragment extractor so metadata placeholders can still be
		// detected and user-facing names remain visible.
	}

	// For standard URIs, extract from URL fragment (#name)
	if idx := strings.LastIndex(uri, "#"); idx != -1 && idx < len(uri)-1 {
		fragment := uri[idx+1:]
		if decoded, err := url.QueryUnescape(fragment); err == nil && decoded != "" {
			return strings.TrimSpace(decoded)
		}
		return strings.TrimSpace(fragment)
	}

	return ""
}

func (c *Config) normalize() error {
	if c.Mode == "" {
		c.Mode = "pool"
	}
	// Normalize mode name: support both multi-port and multi_port
	if c.Mode == "multi_port" {
		c.Mode = "multi-port"
	}
	switch c.Mode {
	case "pool", "multi-port", "hybrid":
	default:
		return fmt.Errorf("unsupported mode %q (use 'pool', 'multi-port', or 'hybrid')", c.Mode)
	}
	if c.Listener.Address == "" {
		c.Listener.Address = "0.0.0.0"
	}
	if c.Listener.Port == 0 {
		c.Listener.Port = 2323
	}
	if c.Pool.Mode == "" {
		c.Pool.Mode = "sequential"
	}
	if c.Pool.FailureThreshold <= 0 {
		c.Pool.FailureThreshold = 3
	}
	if c.Pool.BlacklistDuration <= 0 {
		c.Pool.BlacklistDuration = 24 * time.Hour
	}
	// Multiport defaults: more tolerant threshold + short ban so dedicated ports recover quickly.
	// Explicit 0 multiport_failure_threshold inherits FailureThreshold via Effective*.
	if c.Pool.MultiportFailureThreshold < 0 {
		c.Pool.MultiportFailureThreshold = 0
	}
	if c.Pool.MultiportBlacklistDuration < 0 {
		c.Pool.MultiportBlacklistDuration = 0
	}
	if c.MultiPort.Address == "" {
		c.MultiPort.Address = "0.0.0.0"
	}
	if c.MultiPort.BasePort == 0 {
		c.MultiPort.BasePort = 24000
	}
	if c.AndroidProxy.BasePort == 0 {
		c.AndroidProxy.BasePort = 13001
	}
	if c.AndroidProxy.BasePort == 0 {
		c.AndroidProxy.BasePort = 13001
	}
	if c.Management.Listen == "" {
		c.Management.Listen = "127.0.0.1:9091"
	}
	if c.Management.ProbeTarget == "" {
		c.Management.ProbeTarget = "www.apple.com:80"
	}
	if c.Management.ClashAPIListen == "" {
		c.Management.ClashAPIListen = "127.0.0.1:9092"
	}
	if c.Management.Enabled == nil {
		defaultEnabled := true
		c.Management.Enabled = &defaultEnabled
	}
	if err := c.normalizeManagementAPIKeys(); err != nil {
		return err
	}

	if c.SubscriptionRefresh.Interval <= 0 {
		c.SubscriptionRefresh.Interval = 1 * time.Hour
	}
	c.QualityCheck = c.QualityCheck.Normalized()
	if c.SubscriptionRefresh.Timeout <= 0 {
		c.SubscriptionRefresh.Timeout = 30 * time.Second
	}
	if c.SubscriptionRefresh.HealthCheckTimeout <= 0 {
		c.SubscriptionRefresh.HealthCheckTimeout = 60 * time.Second
	}
	if c.SubscriptionRefresh.DrainTimeout <= 0 {
		c.SubscriptionRefresh.DrainTimeout = 30 * time.Second
	}
	if c.SubscriptionRefresh.MinAvailableNodes <= 0 {
		c.SubscriptionRefresh.MinAvailableNodes = 1
	}
	c.SubscriptionRefresh.FetchConcurrency = normalizeSubscriptionFetchConcurrency(c.SubscriptionRefresh.FetchConcurrency)
	c.FreeProxyFilter = c.FreeProxyFilter.Normalized()
	c.FreeProxyCache = c.FreeProxyCache.Normalized(c.filePath, hasEnabledFreeProxySource(c.FreeProxySources))
	c.FreeProxyPromote = c.FreeProxyPromote.Normalized()
	// Drop previously materialized free-proxy and local-source nodes before
	// recomposing sources. This makes repeated normalize/reload calls idempotent.
	baseNodes := c.Nodes[:0]
	for idx := range c.Nodes {
		if c.Nodes[idx].Source == NodeSourceFreeProxy || c.Nodes[idx].Source == NodeSourceLocal {
			continue
		}
		if c.Nodes[idx].Source == "" {
			c.Nodes[idx].Source = NodeSourceInline
		}
		baseNodes = append(baseNodes, c.Nodes[idx])
	}
	c.Nodes = baseNodes

	// Load nodes from file if specified (but NOT if subscriptions exist - subscription takes priority)
	if c.NodesFile != "" && len(c.Subscriptions) == 0 {
		fileNodes, err := loadNodesFromFile(c.NodesFile)
		if err != nil {
			return fmt.Errorf("load nodes from file %q: %w", c.NodesFile, err)
		}
		for idx := range fileNodes {
			fileNodes[idx].Source = NodeSourceFile
			fileNodes[idx].SubscriptionName = ""
			fileNodes[idx].SubscriptionID = ""
		}
		c.Nodes = append(c.Nodes, fileNodes...)
	}

	// Append subscription nodes to inline nodes. When subscriptions are set,
	// the nodes file is a subscription cache rather than an independent source.
	if len(c.Subscriptions) > 0 {
		var subNodes []NodeConfig
		subTimeout := c.SubscriptionRefresh.Timeout
		for _, subURL := range c.Subscriptions {
			nodes, err := loadNodesFromSubscription(subURL, subTimeout)
			if err != nil {
				log.Printf("⚠️ Failed to load subscription %s: %v (skipping)", RedactURL(subURL), err)
				continue
			}
			log.Printf("✅ Loaded %d nodes from subscription", len(nodes))
			subNodes = append(subNodes, nodes...)
		}

		nodesFilePath := c.NodesFile
		if nodesFilePath == "" {
			nodesFilePath = filepath.Join(filepath.Dir(c.filePath), "nodes.txt")
			c.NodesFile = nodesFilePath
		}

		cachedNodes, _ := loadNodesFromFile(nodesFilePath)
		writeCache := len(subNodes) > 0
		if len(cachedNodes) > len(subNodes) {
			// ponytail: aggregate cache is enough; use per-subscription cache only if stale nodes become a real problem.
			log.Printf("⚠️  Subscription fetch returned %d nodes, keeping %d cached nodes from %s", len(subNodes), len(cachedNodes), nodesFilePath)
			writeCache = MergeSubscriptionNames(cachedNodes, subNodes)
			subNodes = cachedNodes
		}
		if writeCache {
			if err := writeNodesToFile(nodesFilePath, subNodes); err != nil {
				log.Printf("⚠️ Failed to write nodes to %q: %v", nodesFilePath, err)
			} else {
				log.Printf("✅ Written %d subscription nodes to %s", len(subNodes), nodesFilePath)
			}
		}

		for idx := range subNodes {
			subNodes[idx].Source = NodeSourceSubscription
		}
		c.Nodes = append(c.Nodes, subNodes...)
	}

	// Load nodes from configured free proxy sources after inline/file/subscription
	// nodes. These are bounded, deduplicated runtime-only inputs and are
	// intentionally not persisted back to nodes.txt or config.yaml.
	if err := c.appendFreeProxyNodes(); err != nil {
		return err
	}

	if err := c.ComposeLocalNodes(); err != nil {
		return err
	}
	if len(c.Nodes) == 0 {
		return errors.New("config.nodes cannot be empty (configure nodes in config or use nodes_file)")
	}
	reservedPorts := make(map[uint16]bool)
	for _, node := range c.Nodes {
		if node.Port > 0 {
			reservedPorts[node.Port] = true
		}
	}
	if c.Mode == "hybrid" {
		reservedPorts[c.Listener.Port] = true
	}
	portCursor := c.MultiPort.BasePort
	for idx := range c.Nodes {
		for c.Nodes[idx].Port == 0 && reservedPorts[portCursor] {
			if portCursor == 65535 {
				return errors.New("no available node ports")
			}
			portCursor++
		}
		c.Nodes[idx].Name = strings.TrimSpace(c.Nodes[idx].Name)
		c.Nodes[idx].URI = strings.TrimSpace(c.Nodes[idx].URI)

		if c.Nodes[idx].URI == "" {
			return fmt.Errorf("node %d is missing uri", idx)
		}

		// Auto-extract name from URI if not provided
		if c.Nodes[idx].Name == "" {
			c.Nodes[idx].Name = ExtractNodeName(c.Nodes[idx].URI)
		}
		// Fallback to default name if still empty
		if c.Nodes[idx].Name == "" {
			c.Nodes[idx].Name = fmt.Sprintf("node-%d", idx)
		}

		// Auto-assign port in multi-port/hybrid mode, skip occupied ports.
		// Free-proxy nodes are not assigned individual ports — they route through
		// the shared pool listener and do not need per-node port binding.
		isFreeProxy := c.Nodes[idx].Source == NodeSourceFreeProxy
		if c.Nodes[idx].Port == 0 && (c.Mode == "multi-port" || c.Mode == "hybrid") && !isFreeProxy {
			for reservedPorts[portCursor] || !IsPortAvailable(c.MultiPort.Address, portCursor) {
				log.Printf("⚠️  Port %d is reserved or in use, trying next port", portCursor)
				if portCursor == 65535 {
					return fmt.Errorf("no available ports found starting from %d", c.MultiPort.BasePort)
				}
				portCursor++
			}
			reservedPorts[portCursor] = true
			c.Nodes[idx].Port = portCursor
			portCursor++
		} else if c.Nodes[idx].Port == 0 && !isFreeProxy {
			c.Nodes[idx].Port = portCursor
			portCursor++
		}

		if !isFreeProxy && (c.Mode == "multi-port" || c.Mode == "hybrid") {
			if c.Nodes[idx].Username == "" {
				c.Nodes[idx].Username = c.MultiPort.Username
				c.Nodes[idx].Password = c.MultiPort.Password
			}
		}
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}

	// Log config defaults
	c.normalizeLogConfig()

	// Auto-fix port conflicts in hybrid mode (pool port vs multi-port)
	if c.Mode == "hybrid" {
		poolPort := c.Listener.Port
		usedPorts := make(map[uint16]bool)
		usedPorts[poolPort] = true
		for idx := range c.Nodes {
			usedPorts[c.Nodes[idx].Port] = true
		}
		for idx := range c.Nodes {
			if c.Nodes[idx].Port == poolPort {
				// Find next available port
				newPort := c.Nodes[idx].Port + 1
				for usedPorts[newPort] || !IsPortAvailable(c.MultiPort.Address, newPort) {
					newPort++
					if newPort > 65535 {
						return fmt.Errorf("no available port for node %q after conflict with pool port %d", c.Nodes[idx].Name, poolPort)
					}
				}
				log.Printf("⚠️  Node %q port %d conflicts with pool port, reassigned to %d", c.Nodes[idx].Name, poolPort, newPort)
				usedPorts[newPort] = true
				c.Nodes[idx].Port = newPort
			}
		}
	}

	return nil
}

// BuildPortMap creates a mapping from node URI to port for existing nodes.
// This is used to preserve port assignments when reloading configuration.
func (c *Config) BuildPortMap() map[string]uint16 {
	portMap := make(map[string]uint16)
	for _, node := range c.Nodes {
		if node.Port > 0 {
			portMap[node.NodeKey()] = node.Port
		}
	}
	return portMap
}

// NormalizeWithPortMap applies defaults and validation, preserving port assignments
// for nodes that exist in the provided port map.
func (c *Config) NormalizeWithPortMap(portMap map[string]uint16) error {
	if c.Mode == "" {
		c.Mode = "pool"
	}
	if c.Mode == "multi_port" {
		c.Mode = "multi-port"
	}
	switch c.Mode {
	case "pool", "multi-port", "hybrid":
	default:
		return fmt.Errorf("unsupported mode %q (use 'pool', 'multi-port', or 'hybrid')", c.Mode)
	}
	if c.Listener.Address == "" {
		c.Listener.Address = "0.0.0.0"
	}
	if c.Listener.Port == 0 {
		c.Listener.Port = 2323
	}
	if c.Pool.Mode == "" {
		c.Pool.Mode = "sequential"
	}
	if c.Pool.FailureThreshold <= 0 {
		c.Pool.FailureThreshold = 3
	}
	if c.Pool.BlacklistDuration <= 0 {
		c.Pool.BlacklistDuration = 24 * time.Hour
	}
	// Clamp invalid multiport overrides; 0 inherits via Effective* helpers.
	if c.Pool.MultiportFailureThreshold < 0 {
		c.Pool.MultiportFailureThreshold = 0
	}
	if c.Pool.MultiportBlacklistDuration < 0 {
		c.Pool.MultiportBlacklistDuration = 0
	}
	if c.MultiPort.Address == "" {
		c.MultiPort.Address = "0.0.0.0"
	}
	if c.MultiPort.BasePort == 0 {
		c.MultiPort.BasePort = 24000
	}
	if c.Management.Listen == "" {
		c.Management.Listen = "127.0.0.1:9091"
	}
	if c.Management.ProbeTarget == "" {
		c.Management.ProbeTarget = "www.apple.com:80"
	}
	if c.Management.Enabled == nil {
		defaultEnabled := true
		c.Management.Enabled = &defaultEnabled
	}
	if err := c.normalizeManagementAPIKeys(); err != nil {
		return err
	}
	if c.SubscriptionRefresh.Interval <= 0 {
		c.SubscriptionRefresh.Interval = 1 * time.Hour
	}
	if c.SubscriptionRefresh.Timeout <= 0 {
		c.SubscriptionRefresh.Timeout = 30 * time.Second
	}
	if c.SubscriptionRefresh.HealthCheckTimeout <= 0 {
		c.SubscriptionRefresh.HealthCheckTimeout = 60 * time.Second
	}
	if c.SubscriptionRefresh.DrainTimeout <= 0 {
		c.SubscriptionRefresh.DrainTimeout = 30 * time.Second
	}
	if c.SubscriptionRefresh.MinAvailableNodes <= 0 {
		c.SubscriptionRefresh.MinAvailableNodes = 1
	}
	c.SubscriptionRefresh.FetchConcurrency = normalizeSubscriptionFetchConcurrency(c.SubscriptionRefresh.FetchConcurrency)
	c.FreeProxyFilter = c.FreeProxyFilter.Normalized()
	c.FreeProxyCache = c.FreeProxyCache.Normalized(c.filePath, hasEnabledFreeProxySource(c.FreeProxySources))
	c.FreeProxyPromote = c.FreeProxyPromote.Normalized()

	// Source fetch/probe work is optional: commit callers already hold a
	// prepared snapshot and must not perform network work under their gate.
	if !c.runtimeSourcesOnly {
		// Drop previously materialized free-proxy and local-source nodes before
		// recomposing sources. This makes repeated reload calls idempotent.
		baseNodes := c.Nodes[:0]
		for idx := range c.Nodes {
			if c.Nodes[idx].Source == NodeSourceFreeProxy || c.Nodes[idx].Source == NodeSourceLocal {
				continue
			}
			if c.Nodes[idx].Source == "" {
				c.Nodes[idx].Source = NodeSourceInline
			}
			baseNodes = append(baseNodes, c.Nodes[idx])
		}
		c.Nodes = baseNodes
		if err := c.appendFreeProxyNodesFiltered(); err != nil {
			return err
		}
	}

	if err := c.ComposeLocalNodes(); err != nil {
		return err
	}
	if len(c.Nodes) == 0 {
		return errors.New("config.nodes cannot be empty")
	}

	// Build set of ports already assigned from portMap
	usedPorts := make(map[uint16]bool)
	if c.Mode == "hybrid" {
		usedPorts[c.Listener.Port] = true
	}

	// First pass: assign ports from portMap for existing nodes
	for idx := range c.Nodes {
		c.Nodes[idx].Name = strings.TrimSpace(c.Nodes[idx].Name)
		c.Nodes[idx].URI = strings.TrimSpace(c.Nodes[idx].URI)
		if c.Nodes[idx].URI == "" {
			return fmt.Errorf("node %d is missing uri", idx)
		}

		// Auto-extract name from URI if not provided
		if c.Nodes[idx].Name == "" {
			c.Nodes[idx].Name = ExtractNodeName(c.Nodes[idx].URI)
		}
		if c.Nodes[idx].Name == "" {
			c.Nodes[idx].Name = fmt.Sprintf("node-%d", idx)
		}

		// Check if this node has a preserved port from portMap.
		// 若该端口已被同一配置里的其他节点占用（重复 URI 会被 canonicalNodeURI
		// 折叠成同一个 key，两个条目都被 portMap 赋到同一端口；hybrid 下还可能
		// 撞上共享池 Listener.Port），保留它会生成一个自身互相冲突的 sing-box
		// 配置——两个 inbound 同端口，Start 必失败并触发反复搬移。此时跳过保留，
		// 留给第二遍分配新端口。
		if c.Mode == "multi-port" || c.Mode == "hybrid" {
			nodeKey := c.Nodes[idx].NodeKey()
			if existingPort, ok := portMap[nodeKey]; ok && existingPort > 0 {
				if usedPorts[existingPort] {
					log.Printf("⚠️  Port %d for node %q already used, assigning a new port", existingPort, c.Nodes[idx].Name)
				} else {
					c.Nodes[idx].Port = existingPort
					usedPorts[existingPort] = true
					log.Printf("✅ Preserved port %d for node %q", existingPort, c.Nodes[idx].Name)
				}
			}
		}
	}

	// Second pass: assign new ports for nodes without preserved ports
	reservedPorts := make(map[uint16]bool)
	for _, node := range c.Nodes {
		if node.Port > 0 {
			reservedPorts[node.Port] = true
		}
	}
	if c.Mode == "hybrid" {
		reservedPorts[c.Listener.Port] = true
	}
	portCursor := c.MultiPort.BasePort
	for idx := range c.Nodes {
		for c.Nodes[idx].Port == 0 && reservedPorts[portCursor] {
			if portCursor == 65535 {
				return errors.New("no available node ports")
			}
			portCursor++
		}
		isFreeProxy := c.Nodes[idx].Source == NodeSourceFreeProxy
		if c.Nodes[idx].Port == 0 && (c.Mode == "multi-port" || c.Mode == "hybrid") && !isFreeProxy {
			// Find next available port that's not used
			for reservedPorts[portCursor] || usedPorts[portCursor] || !IsPortAvailable(c.MultiPort.Address, portCursor) {
				if portCursor == 65535 {
					return fmt.Errorf("no available ports found starting from %d", c.MultiPort.BasePort)
				}
				portCursor++
			}
			reservedPorts[portCursor] = true
			c.Nodes[idx].Port = portCursor
			usedPorts[portCursor] = true
			log.Printf("📌 Assigned new port %d for node %q", portCursor, c.Nodes[idx].Name)
			portCursor++
		} else if c.Nodes[idx].Port == 0 && !isFreeProxy {
			c.Nodes[idx].Port = portCursor
			portCursor++
		}

		// Apply default credentials
		if !isFreeProxy && (c.Mode == "multi-port" || c.Mode == "hybrid") {
			if c.Nodes[idx].Username == "" {
				c.Nodes[idx].Username = c.MultiPort.Username
				c.Nodes[idx].Password = c.MultiPort.Password
			}
		}
	}

	if c.LogLevel == "" {
		c.LogLevel = "info"
	}

	c.normalizeLogConfig()

	return nil
}

// normalizeLogConfig applies defaults to the log config.
func (c *Config) normalizeLogConfig() {
	if c.Log.Output == "" {
		c.Log.Output = "stdout"
	}
	if c.Log.File == "" {
		c.Log.File = "logs/easy_proxies.log"
	}
	// Resolve relative log file path against config dir
	if c.filePath != "" && !filepath.IsAbs(c.Log.File) {
		c.Log.File = filepath.Join(filepath.Dir(c.filePath), c.Log.File)
	}
	if c.Log.MaxSize <= 0 {
		c.Log.MaxSize = 50
	}
	if c.Log.MaxBackups <= 0 {
		c.Log.MaxBackups = 3
	}
	if c.Log.MaxAge <= 0 {
		c.Log.MaxAge = 7
	}
}

// ManagementEnabled reports whether the monitoring endpoint should run.
func (c *Config) ManagementEnabled() bool {
	if c.Management.Enabled == nil {
		return true
	}
	return *c.Management.Enabled
}

// NormalizeManagementAuth re-validates api_keys / cors_origins after settings PUT.
func (c *Config) NormalizeManagementAuth() error {
	return c.normalizeManagementAPIKeys()
}

// normalizeManagementAPIKeys trims, validates, and deduplicates API keys.
func (c *Config) normalizeManagementAPIKeys() error {
	if c == nil {
		return nil
	}
	if len(c.Management.APIKeys) == 0 {
		// Trim empty cors origin entries only.
		c.Management.CORSOrigins = normalizeCORSOrigins(c.Management.CORSOrigins)
		return nil
	}
	seen := make(map[string]string, len(c.Management.APIKeys))
	out := make([]APIKeyConfig, 0, len(c.Management.APIKeys))
	for i, raw := range c.Management.APIKeys {
		key := strings.TrimSpace(raw.Key)
		if key == "" {
			// Skip blank slots so partial YAML edits don't break load.
			continue
		}
		role := strings.ToLower(strings.TrimSpace(raw.Role))
		if role == "" {
			role = "read"
		}
		if role != "read" && role != "admin" {
			return fmt.Errorf("management.api_keys[%d]: invalid role %q (use read or admin)", i, raw.Role)
		}
		name := strings.TrimSpace(raw.Name)
		if name == "" {
			name = fmt.Sprintf("key-%d", i+1)
		}
		if prev, ok := seen[key]; ok {
			return fmt.Errorf("management.api_keys: duplicate key shared by %q and %q", prev, name)
		}
		seen[key] = name
		enabled := raw.Enabled
		out = append(out, APIKeyConfig{
			Name:    name,
			Key:     key,
			Role:    role,
			Enabled: enabled,
		})
	}
	c.Management.APIKeys = out
	c.Management.CORSOrigins = normalizeCORSOrigins(c.Management.CORSOrigins)
	// Enabled API keys force auth on /api/*. Without a WebUI password there is no
	// safe browser login path (minting an admin session would be unauthenticated).
	if len(c.Management.EnabledAPIKeys()) > 0 && strings.TrimSpace(c.Management.Password) == "" {
		return fmt.Errorf("management.password is required when management.api_keys are enabled")
	}
	return nil
}

func normalizeCORSOrigins(origins []string) []string {
	if len(origins) == 0 {
		return nil
	}
	out := make([]string, 0, len(origins))
	seen := make(map[string]struct{}, len(origins))
	for _, o := range origins {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		if _, ok := seen[o]; ok {
			continue
		}
		seen[o] = struct{}{}
		out = append(out, o)
	}
	return out
}

// EnabledAPIKeys returns enabled management API keys (copy).
func (c ManagementConfig) EnabledAPIKeys() []APIKeyConfig {
	if len(c.APIKeys) == 0 {
		return nil
	}
	out := make([]APIKeyConfig, 0, len(c.APIKeys))
	for _, k := range c.APIKeys {
		if !k.EnabledValue() {
			continue
		}
		if strings.TrimSpace(k.Key) == "" {
			continue
		}
		out = append(out, k)
	}
	return out
}

// loadNodesFromFile reads a nodes file where each line is a proxy URI
// Lines starting with # are comments, empty lines are ignored
func loadNodesFromFile(path string) ([]NodeConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	nodes, err := parseNodesFromContent(string(data))
	if err == nil {
		applySubscriptionCache(string(data), nodes)
	}
	return nodes, err
}

// LoadNodesFromFile reads a nodes file where each non-comment line is a proxy URI.
func LoadNodesFromFile(path string) ([]NodeConfig, error) {
	return loadNodesFromFile(path)
}

// ShouldUseCachedSubscriptionNodes 判断本次订阅抓取结果是否需要回退到本地缓存：
// 缓存不可用或为空时不回退。有缓存时，若本轮没有可用节点，或有抓取失败且
// 本轮节点数少于缓存，则沿用缓存，避免一次刷新缩小节点集。
func ShouldUseCachedSubscriptionNodes(fetched []NodeConfig, cached []NodeConfig, cacheErr error, stats SubscriptionFetchStats) (bool, string) {
	if cacheErr != nil || len(cached) == 0 {
		return false, ""
	}
	if len(fetched) == 0 {
		return true, "all subscriptions failed or returned no usable nodes"
	}
	if stats.Failed > 0 && len(fetched) < len(cached) {
		return true, "partial refresh would reduce the node set"
	}
	return false, ""
}

// normalizeSubscriptionFetchConcurrency 把抓取并发数约束到合法区间，默认 16、上限 32。
func normalizeSubscriptionFetchConcurrency(v int) int {
	if v <= 0 {
		return defaultSubscriptionFetchConcurrency
	}
	if v > maxSubscriptionFetchConcurrency {
		return maxSubscriptionFetchConcurrency
	}
	return v
}

// newSubscriptionHTTPClient 构建带连接池与超时的订阅抓取 HTTP 客户端。
func newSubscriptionHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   minDuration(timeout, 10*time.Second),
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   minDuration(timeout, 10*time.Second),
		ResponseHeaderTimeout: minDuration(timeout, 15*time.Second),
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 {
		return b
	}
	if a < b {
		return a
	}
	return b
}

// RedactURL 脱敏 URL 中的凭据、路径与查询参数后再写日志。
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid-url>"
	}
	u.User = nil
	if u.Path != "" && u.Path != "/" {
		u.Path = "/..."
		u.RawPath = ""
	}
	if u.RawQuery != "" {
		u.RawQuery = "redacted=1"
	}
	u.Fragment = ""
	return u.String()
}

// dedupeSubscriptionURLs 去重订阅 URL（忽略空白条目），返回去重结果与重复数。
func dedupeSubscriptionURLs(urls []string) (unique []string, deduped int) {
	seen := make(map[string]struct{}, len(urls))
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if _, ok := seen[raw]; ok {
			deduped++
			continue
		}
		seen[raw] = struct{}{}
		unique = append(unique, raw)
	}
	return unique, deduped
}

// dedupeNodesByKey 按 NodeKey（退化用 URI）去重节点，结果原地写回切片。
func dedupeNodesByKey(nodes []NodeConfig) ([]NodeConfig, int) {
	if len(nodes) < 2 {
		return nodes, 0
	}
	seen := make(map[string]struct{}, len(nodes))
	out := nodes[:0]
	deduped := 0
	for _, node := range nodes {
		node.URI = strings.TrimSpace(node.URI)
		if node.URI == "" {
			deduped++
			continue
		}
		key := node.NodeKey()
		if key == "" {
			key = node.URI
		}
		if _, ok := seen[key]; ok {
			deduped++
			continue
		}
		seen[key] = struct{}{}
		out = append(out, node)
	}
	return out, deduped
}

// FetchSubscriptionNodes 并发抓取全部订阅 URL，解析并去重，返回节点与统计。
// 多个 worker 共享 jobs/results 通道；上下文取消会中断抓取并计入失败统计。
func FetchSubscriptionNodes(ctx context.Context, urls []string, opts SubscriptionFetchOptions) ([]NodeConfig, SubscriptionFetchStats) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	concurrency := normalizeSubscriptionFetchConcurrency(opts.Concurrency)
	uniqueURLs, dedupedURLs := dedupeSubscriptionURLs(urls)
	stats := SubscriptionFetchStats{
		RequestedURLs: len(urls),
		UniqueURLs:    len(uniqueURLs),
		DedupedURLs:   dedupedURLs,
	}
	if len(uniqueURLs) == 0 {
		return nil, stats
	}

	client := opts.Client
	if client == nil {
		client = newSubscriptionHTTPClient(timeout)
	}

	type result struct {
		url   string
		nodes []NodeConfig
		err   error
	}
	jobs := make(chan string)
	results := make(chan result, len(uniqueURLs))

	workerCount := concurrency
	if workerCount > len(uniqueURLs) {
		workerCount = len(uniqueURLs)
	}
	var wg sync.WaitGroup
	wg.Add(workerCount)
	for i := 0; i < workerCount; i++ {
		go func() {
			defer wg.Done()
			for subURL := range jobs {
				nodes, err := fetchSubscriptionWithClient(ctx, client, subURL, timeout)
				results <- result{url: subURL, nodes: nodes, err: err}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, subURL := range uniqueURLs {
			select {
			case <-ctx.Done():
				return
			case jobs <- subURL:
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()

	byURL := make(map[string][]NodeConfig, len(uniqueURLs))
	processed := 0
	for res := range results {
		processed++
		if res.err != nil {
			stats.Failed++
			stats.LastError = res.err
			if opts.Loggerf != nil {
				opts.Loggerf("⚠️ Failed to load subscription %s: %v (skipping)", RedactURL(res.url), res.err)
			}
			continue
		}
		if len(res.nodes) == 0 {
			stats.Empty++
		} else {
			stats.Successful++
		}
		if opts.Loggerf != nil {
			opts.Loggerf("✅ Loaded %d nodes from subscription %s", len(res.nodes), RedactURL(res.url))
		}
		byURL[res.url] = res.nodes
	}
	if missing := len(uniqueURLs) - processed; missing > 0 {
		if err := ctx.Err(); err != nil {
			stats.Failed += missing
			stats.LastError = err
			if opts.Loggerf != nil {
				opts.Loggerf("⚠️ Subscription fetch context ended before %d subscription URLs were processed: %v", missing, err)
			}
		}
	}

	var allNodes []NodeConfig
	for _, subURL := range uniqueURLs {
		allNodes = append(allNodes, byURL[subURL]...)
	}
	stats.Nodes = len(allNodes)
	allNodes, stats.DedupedNodes = dedupeNodesByKey(allNodes)
	return allNodes, stats
}

// loadNodesFromSubscription 抓取并解析单个订阅 URL（含 scheme/主机校验、body 上限、错误脱敏）。
func loadNodesFromSubscription(subURL string, timeout time.Duration) ([]NodeConfig, error) {
	return fetchSubscriptionWithClient(context.Background(), newSubscriptionHTTPClient(timeout), subURL, timeout)
}

// fetchSubscriptionWithClient 用给定客户端抓取单个订阅并解析；错误信息中不泄露 URL 凭据。
func fetchSubscriptionWithClient(ctx context.Context, client *http.Client, subURL string, timeout time.Duration) ([]NodeConfig, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if ctx == nil {
		ctx = context.Background()
	}
	parsed, err := url.Parse(subURL)
	if err != nil {
		// 解析错误信息会内嵌原始 URL（含 userinfo/query），必须同样脱敏。
		return nil, redactSubscriptionError("parse subscription url", subURL, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("unsupported subscription scheme %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return nil, errors.New("subscription URL is missing host")
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, "GET", subURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	// Use clash-compatible User-Agent to get Clash YAML format from subscription servers
	// This ensures we receive structured YAML with all proxy types (AnyTLS, TUIC, etc.)
	// instead of base64-encoded content that may only contain basic SS nodes
	req.Header.Set("User-Agent", "clash-verge/v2.2.3")
	req.Header.Set("Accept", "*/*")

	resp, err := client.Do(req)
	if err != nil {
		return nil, redactSubscriptionError("fetch subscription", subURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("subscription returned status %d", resp.StatusCode)
	}

	limitedReader := io.LimitReader(resp.Body, maxSubscriptionBodySize+1)
	body, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if len(body) > maxSubscriptionBodySize {
		return nil, fmt.Errorf("subscription response exceeds %d bytes", maxSubscriptionBodySize)
	}

	nodes, err := parseSubscriptionContent(string(body))
	if err != nil {
		return nil, err
	}
	name := subscriptionResponseName(resp.Header, parsed)
	if resp.Request != nil && safeSubscriptionHeaderName(name, resp.Request.URL) == "" {
		name = parsed.Hostname()
	}
	id := subscriptionID(subURL)
	for i := range nodes {
		nodes[i].SubscriptionName = name
		nodes[i].SubscriptionID = id
	}
	return nodes, nil
}

// redactSubscriptionError 把底层错误信息中出现的原始 URL 替换成脱敏形式。
func redactSubscriptionError(op, rawURL string, err error) error {
	if err == nil {
		return nil
	}
	redacted := RedactURL(rawURL)
	message := strings.ReplaceAll(err.Error(), rawURL, redacted)
	if parsed, parseErr := url.Parse(rawURL); parseErr == nil {
		message = strings.ReplaceAll(message, parsed.String(), redacted)
	}
	return fmt.Errorf("%s: %s", op, message)
}

// parseSubscriptionContent tries to parse subscription content in various formats (optimized)
func parseSubscriptionContent(content string) ([]NodeConfig, error) {
	content = strings.TrimSpace(content)

	// Quick check for YAML format (check first 16384 chars for "proxies:")
	sampleSize := 16384
	if len(content) < sampleSize {
		sampleSize = len(content)
	}
	if strings.Contains(content[:sampleSize], "proxies:") {
		return parseClashYAML(content)
	}

	// Check if it's base64 encoded (common for v2ray subscriptions)
	if isBase64(content) {
		decoded, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			// Retry with the standard alphabet and no padding.
			decoded, err = base64.RawStdEncoding.DecodeString(content)
			if err != nil {
				// Not base64, try as plain text
				return parseSubscriptionNodesFromContent(content)
			}
		}
		content = string(decoded)
	}

	// Parse as plain text (one URI per line)
	return parseSubscriptionNodesFromContent(content)
}

// ParseSubscriptionContent parses subscription content in various formats (base64, plain text, Clash YAML).
// This is exported for use by the subscription manager.
func ParseSubscriptionContent(content string) ([]NodeConfig, error) {
	return parseSubscriptionContent(content)
}

func parseNodesFromContent(content string) ([]NodeConfig, error) {
	return parseNodesFromContentWith(content, IsProxyURI)
}

func plainTextSubscriptionProxyURI(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(line))
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return false
	}
	if isSubscriptionMetadataNode(line) {
		return false
	}
	return IsProxyURI(line)
}

func parseSubscriptionNodesFromContent(content string) ([]NodeConfig, error) {
	return parseNodesFromContentWith(content, plainTextSubscriptionProxyURI)
}

// parseNodesFromContentWith reads one URI per line, skipping blanks, comments,
// and lines rejected by validURI.
func parseNodesFromContentWith(content string, validURI func(string) bool) ([]NodeConfig, error) {
	var nodes []NodeConfig
	lines := strings.Split(content, "\n")

	for _, line := range lines {
		line = strings.TrimSpace(line)

		// Skip empty lines and comments
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Check if it's a valid proxy URI
		if validURI(line) {
			nodes = append(nodes, NodeConfig{
				URI: line,
			})
		}
	}

	return nodes, nil
}

func isSubscriptionMetadataName(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return false
	}
	if strings.Contains(name, "套餐") || strings.Contains(name, "到期") {
		return true
	}
	if strings.Contains(name, "流量") && strings.Contains(name, "剩余") {
		return true
	}
	if strings.Contains(name, "重置") && (strings.Contains(name, "剩余") || strings.Contains(name, "下次") || strings.Contains(name, "距离")) {
		return true
	}
	if strings.Contains(name, "expire") || strings.Contains(name, "expired") || strings.Contains(name, "traffic") || strings.Contains(name, "reset") {
		return true
	}
	return false
}

func isSubscriptionMetadataNode(uri string) bool {
	parsed, err := url.Parse(strings.TrimSpace(uri))
	if err != nil {
		return false
	}
	name := ExtractNodeName(uri)
	if isSubscriptionMetadataName(name) {
		return true
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return false
	}
	for _, keyword := range []string{"套餐", "到期", "重置", "剩余", "流量", "expire", "reset", "traffic"} {
		if strings.Contains(strings.ToLower(name), keyword) {
			return true
		}
	}
	return false
}

// isBase64 checks if a string looks like base64 encoded content (optimized version)
func isBase64(s string) bool {
	// Remove whitespace
	s = strings.TrimSpace(s)
	if len(s) == 0 {
		return false
	}

	// Remove newlines for checking
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "\r", "")

	// Quick check: if it contains proxy URI schemes, it's not base64
	if strings.Contains(s, "://") {
		return false
	}

	// Check character set - base64 only contains A-Za-z0-9+/=
	// This is much faster than trying to decode
	for _, c := range s {
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=') {
			return false
		}
	}

	// Length must be multiple of 4 (with padding)
	return len(s)%4 == 0
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// IsProxyURI reports whether s starts with a recognized proxy scheme.
// It does not validate the rest of the URI.
func IsProxyURI(s string) bool {
	schemes := []string{"vmess://", "vless://", "trojan://", "ss://", "ssr://", "hysteria://", "hysteria2://", "hy2://", "tuic://", "socks5://", "socks5h://", "socks://", "http://", "https://", "anytls://"}
	lower := strings.ToLower(s)
	for _, scheme := range schemes {
		if strings.HasPrefix(lower, scheme) {
			return true
		}
	}
	return false
}

// flexInt handles YAML values that may be either int or quoted string.
type flexInt int

func (fi *flexInt) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var intVal int
	if err := unmarshal(&intVal); err == nil {
		*fi = flexInt(intVal)
		return nil
	}
	var strVal string
	if err := unmarshal(&strVal); err != nil {
		return fmt.Errorf("cannot unmarshal port: expected int or string")
	}
	parsed, err := strconv.Atoi(strVal)
	if err != nil {
		return fmt.Errorf("cannot parse port %q as int: %w", strVal, err)
	}
	*fi = flexInt(parsed)
	return nil
}

type clashConfig struct {
	Proxies []clashProxy `yaml:"proxies"`
}

type clashProxy struct {
	Name              string                 `yaml:"name"`
	Type              string                 `yaml:"type"`
	Server            string                 `yaml:"server"`
	Port              flexInt                `yaml:"port"`
	Ports             string                 `yaml:"ports"`
	UUID              string                 `yaml:"uuid"`
	Username          string                 `yaml:"username"`
	Password          string                 `yaml:"password"`
	Cipher            string                 `yaml:"cipher"`
	AlterId           int                    `yaml:"alterId"`
	Network           string                 `yaml:"network"`
	TLS               bool                   `yaml:"tls"`
	SkipCertVerify    bool                   `yaml:"skip-cert-verify"`
	ServerName        string                 `yaml:"servername"`
	SNI               string                 `yaml:"sni"`
	Flow              string                 `yaml:"flow"`
	UDP               bool                   `yaml:"udp"`
	WSOpts            *clashWSOptions        `yaml:"ws-opts"`
	GrpcOpts          *clashGrpcOptions      `yaml:"grpc-opts"`
	RealityOpts       *clashRealityOptions   `yaml:"reality-opts"`
	ClientFingerprint string                 `yaml:"client-fingerprint"`
	Fingerprint       string                 `yaml:"fingerprint"`
	Obfs              string                 `yaml:"obfs"`
	ObfsPassword      string                 `yaml:"obfs-password"`
	Up                int                    `yaml:"up"`
	Down              int                    `yaml:"down"`
	Plugin            string                 `yaml:"plugin"`
	PluginOpts        map[string]interface{} `yaml:"plugin-opts"`
	// TUIC-specific fields
	ALPN                 []string `yaml:"alpn"`
	CongestionController string   `yaml:"congestion-controller"`
	UDPRelayMode         string   `yaml:"udp-relay-mode"`
	// ECH (Encrypted Client Hello) — Clash Meta / mihomo
	ECHOpts *clashECHOptions `yaml:"ech-opts"`
}

type clashWSOptions struct {
	Path    string            `yaml:"path"`
	Headers map[string]string `yaml:"headers"`
}

type clashGrpcOptions struct {
	GrpcServiceName string `yaml:"grpc-service-name"`
}

type clashRealityOptions struct {
	PublicKey string `yaml:"public-key"`
	ShortID   string `yaml:"short-id"`
}

// clashECHOptions maps Clash Meta / mihomo ech-opts.
// sing-box resolves ECH config via DNS HTTPS on the TLS SNI; QueryServerName is
// a mihomo-only dial hint and is intentionally not propagated into the URI.
type clashECHOptions struct {
	Enable          bool   `yaml:"enable"`
	QueryServerName string `yaml:"query-server-name"`
}

// applyECHParams writes ech=1 when Clash ech-opts.enable is true.
func applyECHParams(params url.Values, p clashProxy) {
	if p.ECHOpts != nil && p.ECHOpts.Enable {
		params.Set("ech", "1")
	}
}

func clashClientFingerprint(p clashProxy) string {
	if fp := strings.TrimSpace(p.ClientFingerprint); fp != "" {
		return fp
	}
	return strings.TrimSpace(p.Fingerprint)
}

// parseClashYAML parses Clash YAML format and converts to NodeConfig
func parseClashYAML(content string) ([]NodeConfig, error) {
	var clash clashConfig
	if err := yaml.Unmarshal([]byte(content), &clash); err != nil {
		return nil, fmt.Errorf("parse clash yaml: %w", err)
	}

	var nodes []NodeConfig
	for _, proxy := range clash.Proxies {
		uri := convertClashProxyToURI(proxy)
		if uri != "" {
			if isSubscriptionMetadataName(proxy.Name) || isSubscriptionMetadataNode(uri) {
				continue
			}
			nodes = append(nodes, NodeConfig{
				Name: proxy.Name,
				URI:  uri,
			})
		}
	}

	return nodes, nil
}

// convertClashProxyToURI converts a Clash proxy config to a standard URI
func convertClashProxyToURI(p clashProxy) string {
	switch strings.ToLower(p.Type) {
	case "vmess":
		return buildVMessURI(p)
	case "vless":
		return buildVLESSURI(p)
	case "trojan":
		return buildTrojanURI(p)
	case "anytls":
		return buildAnyTLSURI(p)
	case "ss", "shadowsocks":
		return buildShadowsocksURI(p)
	case "hysteria2", "hy2":
		return buildHysteria2URI(p)
	case "tuic":
		return buildTUICURI(p)
	case "http", "https":
		return buildHTTPProxyURI(p)
	default:
		return ""
	}
}

func buildHTTPProxyURI(p clashProxy) string {
	scheme := strings.ToLower(p.Type)
	if scheme == "http" && p.TLS {
		scheme = "https"
	}
	port := int(p.Port)
	if port == 0 {
		if scheme == "https" {
			port = 443
		} else {
			port = 8080
		}
	}
	u := &url.URL{
		Scheme: scheme,
		Host:   net.JoinHostPort(p.Server, strconv.Itoa(port)),
	}
	if p.Password != "" {
		u.User = url.UserPassword(p.Username, p.Password)
	} else if p.Username != "" {
		u.User = url.User(p.Username)
	}
	if p.Name != "" {
		u.Fragment = p.Name
	}
	return u.String()
}

func buildVMessURI(p clashProxy) string {
	params := url.Values{}
	if p.Network != "" && p.Network != "tcp" {
		params.Set("type", p.Network)
	}
	if p.TLS {
		params.Set("security", "tls")
		if p.ServerName != "" {
			params.Set("sni", p.ServerName)
		} else if p.SNI != "" {
			params.Set("sni", p.SNI)
		}
	}
	if p.WSOpts != nil {
		if p.WSOpts.Path != "" {
			params.Set("path", p.WSOpts.Path)
		}
		if host, ok := p.WSOpts.Headers["Host"]; ok {
			params.Set("host", host)
		}
	}
	if fingerprint := clashClientFingerprint(p); fingerprint != "" {
		params.Set("fp", fingerprint)
	}
	applyECHParams(params, p)

	query := ""
	if len(params) > 0 {
		query = "?" + params.Encode()
	}

	return fmt.Sprintf("vmess://%s@%s:%d%s#%s", p.UUID, p.Server, int(p.Port), query, url.QueryEscape(p.Name))
}

func buildVLESSURI(p clashProxy) string {
	params := url.Values{}
	params.Set("encryption", "none")

	if p.Network != "" && p.Network != "tcp" {
		params.Set("type", p.Network)
	}
	if p.Flow != "" {
		params.Set("flow", p.Flow)
	}
	if p.TLS {
		params.Set("security", "tls")
		if p.ServerName != "" {
			params.Set("sni", p.ServerName)
		} else if p.SNI != "" {
			params.Set("sni", p.SNI)
		}
	}
	if p.RealityOpts != nil {
		params.Set("security", "reality")
		if p.RealityOpts.PublicKey != "" {
			params.Set("pbk", p.RealityOpts.PublicKey)
		}
		if p.RealityOpts.ShortID != "" {
			params.Set("sid", p.RealityOpts.ShortID)
		}
		if p.ServerName != "" {
			params.Set("sni", p.ServerName)
		} else if p.SNI != "" {
			params.Set("sni", p.SNI)
		}
	}
	if p.SkipCertVerify {
		params.Set("allowInsecure", "1")
	}
	if len(p.ALPN) > 0 {
		params.Set("alpn", strings.Join(p.ALPN, ","))
	}
	if p.WSOpts != nil {
		if p.WSOpts.Path != "" {
			params.Set("path", p.WSOpts.Path)
		}
		if host, ok := p.WSOpts.Headers["Host"]; ok {
			params.Set("host", host)
		}
	}
	if p.GrpcOpts != nil && p.GrpcOpts.GrpcServiceName != "" {
		params.Set("serviceName", p.GrpcOpts.GrpcServiceName)
	}
	if fingerprint := clashClientFingerprint(p); fingerprint != "" {
		params.Set("fp", fingerprint)
	}
	applyECHParams(params, p)

	return fmt.Sprintf("vless://%s@%s:%d?%s#%s", p.UUID, p.Server, int(p.Port), params.Encode(), url.QueryEscape(p.Name))
}

func buildTrojanURI(p clashProxy) string {
	params := url.Values{}
	if p.ServerName != "" {
		params.Set("sni", p.ServerName)
	} else if p.SNI != "" {
		params.Set("sni", p.SNI)
	}
	if p.SkipCertVerify {
		params.Set("allowInsecure", "1")
	}
	if p.Network != "" && p.Network != "tcp" {
		params.Set("type", p.Network)
	}
	if p.WSOpts != nil {
		if p.WSOpts.Path != "" {
			params.Set("path", p.WSOpts.Path)
		}
		if host, ok := p.WSOpts.Headers["Host"]; ok {
			params.Set("host", host)
		}
	}
	if fingerprint := clashClientFingerprint(p); fingerprint != "" {
		params.Set("fp", fingerprint)
	}
	applyECHParams(params, p)

	query := ""
	if len(params) > 0 {
		query = "?" + params.Encode()
	}

	return fmt.Sprintf("trojan://%s@%s:%d%s#%s", p.Password, p.Server, int(p.Port), query, url.QueryEscape(p.Name))
}

func buildAnyTLSURI(p clashProxy) string {
	params := url.Values{}
	if p.ServerName != "" {
		params.Set("sni", p.ServerName)
	} else if p.SNI != "" {
		params.Set("sni", p.SNI)
	}
	if p.SkipCertVerify {
		params.Set("allowInsecure", "1")
	}
	if fingerprint := clashClientFingerprint(p); fingerprint != "" {
		params.Set("fp", fingerprint)
	}
	if len(p.ALPN) > 0 {
		params.Set("alpn", strings.Join(p.ALPN, ","))
	}
	applyECHParams(params, p)

	query := ""
	if len(params) > 0 {
		query = "?" + params.Encode()
	}

	return fmt.Sprintf("anytls://%s@%s:%d%s#%s", p.Password, p.Server, int(p.Port), query, url.QueryEscape(p.Name))
}

func buildShadowsocksURI(p clashProxy) string {
	// Encode method:password in base64
	userInfo := base64.StdEncoding.EncodeToString([]byte(p.Cipher + ":" + p.Password))
	return fmt.Sprintf("ss://%s@%s:%d#%s", userInfo, p.Server, int(p.Port), url.QueryEscape(p.Name))
}

func buildHysteria2URI(p clashProxy) string {
	params := url.Values{}
	if p.ServerName != "" {
		params.Set("sni", p.ServerName)
	} else if p.SNI != "" {
		params.Set("sni", p.SNI)
	}
	if p.SkipCertVerify {
		params.Set("insecure", "1")
	}
	if fingerprint := clashClientFingerprint(p); fingerprint != "" {
		params.Set("fp", fingerprint)
	}
	if len(p.ALPN) > 0 {
		params.Set("alpn", strings.Join(p.ALPN, ","))
	}
	if p.Up > 0 {
		params.Set("upMbps", strconv.Itoa(p.Up))
	}
	if p.Down > 0 {
		params.Set("downMbps", strconv.Itoa(p.Down))
	}
	if p.Obfs != "" {
		params.Set("obfs", p.Obfs)
		if p.ObfsPassword != "" {
			params.Set("obfs-password", p.ObfsPassword)
		}
	}
	if strings.TrimSpace(p.Ports) != "" {
		params.Set("ports", normalizeHysteria2PortsValue(strings.TrimSpace(p.Ports)))
	}

	query := ""
	if len(params) > 0 {
		query = "?" + params.Encode()
	}

	port := int(p.Port)
	if port <= 0 {
		port = 443
	}

	return fmt.Sprintf("hysteria2://%s@%s:%d%s#%s", p.Password, p.Server, port, query, url.QueryEscape(p.Name))
}

func normalizeHysteria2PortsValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}

	parts := strings.Split(value, ",")
	normalized := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, ":") {
			normalized = append(normalized, part)
			continue
		}
		if strings.Count(part, "-") == 1 {
			normalized = append(normalized, strings.Replace(part, "-", ":", 1))
			continue
		}
		normalized = append(normalized, part)
	}

	return strings.Join(normalized, ",")
}

func buildTUICURI(p clashProxy) string {
	params := url.Values{}
	if p.ServerName != "" {
		params.Set("sni", p.ServerName)
	} else if p.SNI != "" {
		params.Set("sni", p.SNI)
	}
	if p.SkipCertVerify {
		params.Set("allowInsecure", "1")
	}
	if p.CongestionController != "" {
		params.Set("congestion_control", p.CongestionController)
	}
	if p.UDPRelayMode != "" {
		params.Set("udp_relay_mode", p.UDPRelayMode)
	}
	if len(p.ALPN) > 0 {
		params.Set("alpn", strings.Join(p.ALPN, ","))
	}

	query := ""
	if len(params) > 0 {
		query = "?" + params.Encode()
	}

	// TUIC URI format: tuic://uuid:password@server:port?params#name
	return fmt.Sprintf("tuic://%s:%s@%s:%d%s#%s", p.UUID, p.Password, p.Server, int(p.Port), query, url.QueryEscape(p.Name))
}

// FilePath returns the config file path.
func (c *Config) FilePath() string {
	if c == nil {
		return ""
	}
	return c.filePath
}

// SetFilePath sets the config file path (used when creating config programmatically).
func (c *Config) SetFilePath(path string) {
	if c != nil {
		c.filePath = path
	}
}

// formatNodesFileLine persists a node as URI, embedding name in the fragment when missing.
// This keeps human-readable / promote names across restarts for nodes_file storage.
func formatNodesFileLine(node NodeConfig) string {
	uri := strings.TrimSpace(node.URI)
	if uri == "" {
		return ""
	}
	name := strings.TrimSpace(node.Name)
	if name == "" {
		return uri
	}
	if ExtractNodeName(uri) != "" {
		return uri
	}
	return uri + "#" + url.QueryEscape(name)
}

// writeNodesToFile writes nodes to a file (one URI per line) with file locking.
func writeNodesToFile(path string, nodes []NodeConfig) error {
	return writeNodesFile(path, nodes, formatNodesFileLine)
}

// WriteSubscriptionNodes preserves the raw URIs used by the refresh change detector.
func WriteSubscriptionNodes(path string, nodes []NodeConfig) error {
	return writeNodesFile(path, nodes, func(node NodeConfig) string { return node.URI })
}

func writeNodesFile(path string, nodes []NodeConfig, format func(NodeConfig) string) error {
	var lines []string
	for _, node := range nodes {
		uri := format(node)
		if comment := subscriptionCacheComment(node, uri); comment != "" {
			lines = append(lines, comment)
		}
		lines = append(lines, uri)
	}
	content := strings.Join(lines, "\n")
	if len(lines) > 0 {
		content += "\n"
	}
	// Use file locking for safe concurrent writes
	return writeFileWithLock(path, []byte(content), 0o644)
}

// SaveNodes persists nodes to their appropriate locations based on source.
// - subscription/nodes_file nodes → nodes.txt (or configured nodes_file)
// - inline nodes → config.yaml nodes array
// Config.yaml structure (subscriptions, nodes_file) is preserved.
func (c *Config) SaveNodes() error {
	if c == nil {
		return errors.New("config is nil")
	}
	if c.filePath == "" {
		return errors.New("config file path is unknown")
	}

	// Separate nodes by source
	var inlineNodes []NodeConfig
	var fileNodes []NodeConfig

	for _, node := range ExpandNodeOrigins(c.Nodes) {
		// Create a clean copy without runtime fields for saving
		cleanNode := NodeConfig{
			Name:     node.Name,
			URI:      node.URI,
			Port:     node.Port,
			Username: node.Username,
			Password: node.Password,
		}
		switch node.Source {
		case NodeSourceInline:
			inlineNodes = append(inlineNodes, cleanNode)
		case NodeSourceFile, NodeSourceSubscription:
			cleanNode.SubscriptionName = node.SubscriptionName
			cleanNode.SubscriptionID = node.SubscriptionID
			fileNodes = append(fileNodes, cleanNode)
		case NodeSourceFreeProxy:
			// Free proxy source nodes are loaded from external sources at runtime.
			// Do not persist them into config.yaml or nodes.txt.
			continue
		case NodeSourceLocal:
			// Materialized local-source nodes are runtime-only. The authoritative
			// copy lives in config local_sources entries; never write them to
			// config.yaml's nodes array or nodes.txt.
			continue
		default:
			// Default to file nodes for unknown source
			fileNodes = append(fileNodes, cleanNode)
		}
	}

	// Write file-based nodes to nodes.txt
	if len(fileNodes) > 0 || c.NodesFile != "" {
		nodesFilePath := c.NodesFile
		if nodesFilePath == "" {
			nodesFilePath = filepath.Join(filepath.Dir(c.filePath), "nodes.txt")
		}
		if err := writeNodesToFile(nodesFilePath, fileNodes); err != nil {
			return fmt.Errorf("write nodes file %q: %w", nodesFilePath, err)
		}
	}

	return c.updateConfigFile(func(saveCfg *Config) error {
		saveCfg.Nodes = inlineNodes
		saveCfg.ManualRegionOverrides = c.ManualRegionOverrides
		return nil
	})
}

// Save is deprecated, use SaveNodes instead.
// This method is kept for backward compatibility but now delegates to SaveNodes.
func (c *Config) Save() error {
	return c.SaveNodes()
}

// SaveSettings persists only config settings (external_ip, probe_target, skip_cert_verify)
// without touching nodes.txt. Use this for settings API updates.
func (c *Config) SaveSettings() error {
	if c == nil {
		return errors.New("config is nil")
	}
	if c.filePath == "" {
		return errors.New("config file path is unknown")
	}

	return c.updateConfigFile(func(saveCfg *Config) error {
		saveCfg.ExternalIP = c.ExternalIP
		saveCfg.Management.ProbeTarget = c.Management.ProbeTarget
		saveCfg.SkipCertVerify = c.SkipCertVerify
		saveCfg.UpstreamProxy = c.UpstreamProxy
		saveCfg.UpstreamProxyFallback = c.UpstreamProxyFallback
		saveCfg.UpstreamProxyBypass = c.UpstreamProxyBypass
		saveCfg.Log = c.Log
		saveCfg.Subscriptions = c.Subscriptions
		saveCfg.SubscriptionRefresh = c.SubscriptionRefresh
		saveCfg.QualityCheck = c.QualityCheck
		saveCfg.FreeProxySources = c.FreeProxySources
		saveCfg.FreeProxyMaxNodes = c.FreeProxyMaxNodes
		saveCfg.FreeProxyFilter = c.FreeProxyFilter
		saveCfg.FreeProxyCache = c.FreeProxyCache
		saveCfg.FreeProxyPromote = c.FreeProxyPromote
		saveCfg.ManualRegionOverrides = c.ManualRegionOverrides
		saveCfg.GeoIP = c.GeoIP
		saveCfg.Mode = c.Mode
		saveCfg.Listener = c.Listener
		saveCfg.MultiPort = c.MultiPort
		saveCfg.AndroidProxy = c.AndroidProxy
		saveCfg.Pool = c.Pool
		saveCfg.Management = c.Management

		return nil
	})
}

// IsPortAvailable checks if a port is available for binding.
func IsPortAvailable(address string, port uint16) bool {
	addr := fmt.Sprintf("%s:%d", address, port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// writeFileWithLock writes data to a file with exclusive locking.
func writeFileWithLock(path string, data []byte, perm os.FileMode) error {
	return withConfigLock(path, func() error { return atomicConfigWrite(path, data) })
}

// RefreshFreeProxyCache downloads configured free-proxy sources, applies the
// optional prefilter, and atomically writes accepted proxy URIs into the cache.
// Runtime startup/reload can then use the cache without blocking on network IO.
func (c *Config) RefreshFreeProxyCache(ctx context.Context) (int, error) {
	summary, err := c.RefreshFreeProxyCacheSummary(ctx)
	return summary.Count, err
}

// FreeProxySourceRefreshResult records one source refresh outcome.
type FreeProxySourceRefreshResult struct {
	Name       string `json:"name"`
	Enabled    bool   `json:"enabled"`
	Candidates int    `json:"candidates"`
	Accepted   int    `json:"accepted"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

type FreeProxyCacheRefreshSummary struct {
	Count        int
	CacheUpdated bool
	Sources      []FreeProxySourceRefreshResult
}

type freeProxySourceRefreshInternalResult struct {
	idx        int
	name       string
	candidates int
	nodes      []nodesource.Node
	durationMS int64
	err        error
}

// RefreshFreeProxyCacheDetailed is RefreshFreeProxyCache with per-source
// telemetry suitable for API/UI status reporting.
func (c *Config) RefreshFreeProxyCacheDetailed(ctx context.Context) (int, []FreeProxySourceRefreshResult, error) {
	summary, err := c.RefreshFreeProxyCacheSummary(ctx)
	return summary.Count, summary.Sources, err
}

func (c *Config) RefreshFreeProxyCacheSummary(ctx context.Context) (FreeProxyCacheRefreshSummary, error) {
	if c == nil {
		return FreeProxyCacheRefreshSummary{}, errors.New("config is nil")
	}
	cache := c.FreeProxyCache.Normalized(c.filePath, hasEnabledFreeProxySource(c.FreeProxySources))
	if !cache.EnabledValue() || strings.TrimSpace(cache.Path) == "" || len(c.FreeProxySources) == 0 {
		return FreeProxyCacheRefreshSummary{}, nil
	}

	signature := c.freeProxyCacheSignature(cache)
	cacheSignatureMatches := freeProxyCacheSignatureMatches(cache.Path, signature)
	if count, fresh := freshCachedFreeProxyNodeCount(cache.Path, cache.MaxAge, time.Now()); fresh && count > 0 && cacheSignatureMatches {
		log.Printf("ℹ️ Free proxy cache %q is fresh; reusing %d cached nodes without remote refresh", cache.Path, count)
		return FreeProxyCacheRefreshSummary{Count: count, CacheUpdated: false, Sources: sourceRefreshResults(c.FreeProxySources, nil)}, nil
	}

	filter := c.FreeProxyFilter.Normalized()
	workers := cache.Workers
	if workers <= 0 {
		workers = 1
	}
	if workers > len(c.FreeProxySources) {
		workers = len(c.FreeProxySources)
	}
	if workers <= 0 {
		return FreeProxyCacheRefreshSummary{}, nil
	}

	jobs := make(chan int)
	results := make(chan freeProxySourceRefreshInternalResult, len(c.FreeProxySources))
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				select {
				case <-ctx.Done():
					results <- freeProxySourceRefreshInternalResult{idx: idx, err: ctx.Err()}
					continue
				default:
				}
				source := c.FreeProxySources[idx]
				started := time.Now()
				name := strings.TrimSpace(source.Name)
				if name == "" {
					name = firstNonEmptyString(source.File, source.URL, "unnamed")
				}
				provider := nodesource.NewProviderWithProxy(source, c.FreeProxyDownloadProxy)
				// SourceConfig.MaxNodes is an explicit per-source parse cap.
				// When it is unset/0, load the whole source into the background
				// candidate pipeline; only the final cache/runtime activation is
				// bounded by free_proxy_max_nodes.
				nodes, err := provider.LoadLimited(source.MaxNodes)
				candidates := len(nodes)
				if err == nil && filter.Enabled {
					before := len(nodes)
					nodes = filterFreeProxyCandidates(nodes, filter, name, true)
					if before > 0 {
						log.Printf("🔎 Free proxy source %q background prefilter kept %d/%d nodes (min_tier=%s)", name, len(nodes), before, filter.MinTier)
					}
				}
				results <- freeProxySourceRefreshInternalResult{idx: idx, name: name, candidates: candidates, nodes: nodes, durationMS: time.Since(started).Milliseconds(), err: err}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for idx := range c.FreeProxySources {
			select {
			case <-ctx.Done():
				return
			case jobs <- idx:
			}
		}
	}()
	wg.Wait()
	close(results)

	byIndex := make(map[int]freeProxySourceRefreshInternalResult, len(c.FreeProxySources))
	for result := range results {
		byIndex[result.idx] = result
		if result.err != nil && !errors.Is(result.err, context.Canceled) {
			log.Printf("⚠️ Failed to refresh free proxy source %q: %v", result.name, result.err)
		}
	}
	if err := ctx.Err(); err != nil {
		return FreeProxyCacheRefreshSummary{Sources: sourceRefreshResults(c.FreeProxySources, byIndex)}, err
	}

	seen := make(map[string]struct{})
	accepted := make([]string, 0)
	limit := c.FreeProxyMaxNodes
	if limit <= 0 {
		limit = 1 << 30
	}
	for idx := range c.FreeProxySources {
		result := byIndex[idx]
		for _, node := range result.nodes {
			key := canonicalNodeURI(node.URI)
			if key == "" {
				continue
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			accepted = append(accepted, strings.TrimSpace(node.URI))
			if len(accepted) >= limit {
				break
			}
		}
		if len(accepted) >= limit {
			break
		}
	}
	if err := os.MkdirAll(filepath.Dir(cache.Path), 0o755); err != nil {
		return FreeProxyCacheRefreshSummary{Sources: sourceRefreshResults(c.FreeProxySources, byIndex)}, fmt.Errorf("create free proxy cache dir: %w", err)
	}
	if len(accepted) == 0 {
		if count, err := countCachedFreeProxyNodes(cache.Path); err == nil && count > 0 && cacheSignatureMatches {
			log.Printf("ℹ️ Free proxy refresh accepted no new candidates; reusing existing cache %q with %d nodes", cache.Path, count)
			return FreeProxyCacheRefreshSummary{Count: count, CacheUpdated: false, Sources: sourceRefreshResults(c.FreeProxySources, byIndex)}, nil
		}
		if count, err := countCachedFreeProxyNodes(cache.Path); err == nil && count > 0 {
			return FreeProxyCacheRefreshSummary{Sources: sourceRefreshResults(c.FreeProxySources, byIndex)}, errors.New("no free proxy candidates accepted; existing cache signature does not match current config")
		}
		return FreeProxyCacheRefreshSummary{Sources: sourceRefreshResults(c.FreeProxySources, byIndex)}, errors.New("no free proxy candidates accepted; existing cache preserved")
	}
	content := strings.Join(accepted, "\n") + "\n"
	if err := writeFileWithLock(cache.Path, []byte(content), 0o644); err != nil {
		return FreeProxyCacheRefreshSummary{Sources: sourceRefreshResults(c.FreeProxySources, byIndex)}, fmt.Errorf("write free proxy cache: %w", err)
	}
	if err := writeFreeProxyCacheSignature(cache.Path, signature); err != nil {
		return FreeProxyCacheRefreshSummary{Sources: sourceRefreshResults(c.FreeProxySources, byIndex)}, fmt.Errorf("write free proxy cache metadata: %w", err)
	}
	log.Printf("✅ Refreshed free proxy cache %q with %d accepted nodes", cache.Path, len(accepted))
	return FreeProxyCacheRefreshSummary{Count: len(accepted), CacheUpdated: true, Sources: sourceRefreshResults(c.FreeProxySources, byIndex)}, nil
}

type freeProxyCacheMetadata struct {
	Signature string `json:"signature"`
}

type freeProxyCacheSignatureInput struct {
	Sources      []nodesource.SourceConfig `json:"sources"`
	MaxNodes     int                       `json:"max_nodes"`
	Filter       nodesource.FilterConfig   `json:"filter"`
	CacheWorkers int                       `json:"cache_workers"`
}

func (c *Config) freeProxyCacheSignature(cache FreeProxyCacheConfig) string {
	if c == nil {
		return ""
	}
	input := freeProxyCacheSignatureInput{
		Sources:      append([]nodesource.SourceConfig(nil), c.FreeProxySources...),
		MaxNodes:     c.FreeProxyMaxNodes,
		Filter:       c.FreeProxyFilter.Normalized(),
		CacheWorkers: cache.Workers,
	}
	data, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func freeProxyCacheMetaPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	return path + ".meta.json"
}

func freeProxyCacheSignatureMatches(path, signature string) bool {
	if strings.TrimSpace(signature) == "" {
		return false
	}
	data, err := os.ReadFile(freeProxyCacheMetaPath(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true
		}
		return false
	}
	var meta freeProxyCacheMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return false
	}
	return meta.Signature == signature
}

func writeFreeProxyCacheSignature(path, signature string) error {
	metaPath := freeProxyCacheMetaPath(path)
	if metaPath == "" || strings.TrimSpace(signature) == "" {
		return nil
	}
	data, err := json.MarshalIndent(freeProxyCacheMetadata{Signature: signature}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileWithLock(metaPath, data, 0o644)
}

func freshCachedFreeProxyNodeCount(path string, maxAge time.Duration, now time.Time) (int, bool) {
	path = strings.TrimSpace(path)
	if path == "" || maxAge <= 0 {
		return 0, false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return 0, false
	}
	if now.IsZero() {
		now = time.Now()
	}
	if age := now.Sub(info.ModTime()); age < 0 || age > maxAge {
		return 0, false
	}
	count, err := countCachedFreeProxyNodes(path)
	if err != nil || count <= 0 {
		return 0, false
	}
	return count, true
}

func countCachedFreeProxyNodes(path string) (int, error) {
	if strings.TrimSpace(path) == "" {
		return 0, os.ErrNotExist
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		count++
	}
	return count, nil
}

func sourceRefreshResults(sources []nodesource.SourceConfig, byIndex map[int]freeProxySourceRefreshInternalResult) []FreeProxySourceRefreshResult {
	out := make([]FreeProxySourceRefreshResult, 0, len(sources))
	for idx, source := range sources {
		name := strings.TrimSpace(source.Name)
		if name == "" {
			name = firstNonEmptyString(source.File, source.URL, "unnamed")
		}
		result, ok := byIndex[idx]
		item := FreeProxySourceRefreshResult{Name: name, Enabled: source.EnabledValue()}
		if ok {
			item.Candidates = result.candidates
			item.Accepted = len(result.nodes)
			item.DurationMS = result.durationMS
			if result.err != nil {
				item.Error = result.err.Error()
			}
		}
		out = append(out, item)
	}
	return out
}
