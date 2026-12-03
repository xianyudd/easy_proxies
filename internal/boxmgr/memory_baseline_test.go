//go:build linux && with_clash_api

package boxmgr

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"easy_proxies/internal/config"
	"easy_proxies/internal/monitor"
)

// Run explicitly in a fresh, loopback-only Linux network namespace.
func TestMemoryReloadBaseline(t *testing.T) {
	mode := os.Getenv("EP_MEMORY_BASELINE")
	if mode == "" {
		t.Skip("opt-in memory measurement")
	}
	if mode != "reload" && mode != "idle" && mode != "invalid-config" {
		t.Fatalf("invalid memory baseline mode: %q", mode)
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	loopbackUp := false
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback == 0 {
			t.Fatalf("memory baseline requires a loopback-only namespace, found %s", iface.Name)
		}
		loopbackUp = loopbackUp || iface.Flags&net.FlagUp != 0
	}
	if !loopbackUp {
		t.Fatal("memory baseline requires loopback to be up")
	}
	var idleDuration time.Duration
	if mode == "idle" {
		idleDuration, err = time.ParseDuration(os.Getenv("EP_MEMORY_IDLE_DURATION"))
		if err != nil || idleDuration <= 0 || idleDuration > 4*time.Minute {
			t.Fatal("set EP_MEMORY_IDLE_DURATION to the matching reload work time (up to 4m)")
		}
	}
	rounds := 10
	if mode == "invalid-config" {
		rounds = 3
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	fixture := func(withInvalid bool) *config.Config {
		c := &config.Config{
			Mode:      "hybrid",
			Listener:  config.ListenerConfig{Address: "127.0.0.1", Port: 35400},
			MultiPort: config.MultiPortConfig{Address: "127.0.0.1", BasePort: 35500},
			LogLevel:  "error",
		}
		for i := range 200 {
			addr := fmt.Sprintf("127.0.0.1:%d", 37500+i)
			var uri string
			switch {
			case i < 10:
				uri = "anytls://synthetic@" + addr
			case i < 143:
				uri = fmt.Sprintf("vless://00000000-0000-4000-8000-%012d@%s?security=tls&type=ws", i, addr)
			case i < 170:
				uri = fmt.Sprintf("vmess://00000000-0000-4000-8000-%012d@%s?security=auto", i, addr)
			default:
				uri = "socks5://" + addr
			}
			c.Nodes = append(c.Nodes, config.NodeConfig{Name: fmt.Sprintf("synthetic-%d", i), URI: uri, Source: config.NodeSourceInline, Port: uint16(35500 + i)})
			if withInvalid && (i >= 49 && i < 63 || i >= 160 && i < 162 || i >= 194 && i < 199) {
				c.Nodes = append(c.Nodes, config.NodeConfig{
					Name:   fmt.Sprintf("invalid-%d", i),
					URI:    fmt.Sprintf("vless://00000000-0000-4000-8000-%012d@127.0.0.1:%d?security=tls&type=ws&fp=synthetic-unsupported", 200+i, 37800+i),
					Source: config.NodeSourceSubscription,
					Port:   uint16(35700 + i),
				})
			}
		}
		c.SetFilePath(path)
		return c
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := New(fixture(false), monitor.Config{ProbeTarget: "http://127.0.0.1:37499/generate_204"})
	t.Cleanup(func() {
		cancel()
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)

	var before, afterWork, settled runtime.MemStats
	debug.FreeOSMemory()
	runtime.ReadMemStats(&before)
	started := time.Now()
	var reloadTime time.Duration
	if mode == "idle" {
		time.Sleep(idleDuration)
	} else {
		for i := 0; i < rounds; i++ {
			roundStarted := time.Now()
			if err := m.ReloadWithPortMap(fixture(mode == "invalid-config"), m.CurrentPortMap()); err != nil {
				t.Fatalf("reload %d: %v", i+1, err)
			}
			reloadTime += time.Since(roundStarted)
			time.Sleep(200 * time.Millisecond)
		}
	}
	elapsed := time.Since(started)
	runtime.ReadMemStats(&afterWork)
	// Match the pinned AnyTLS default cleanup interval plus a small margin.
	time.Sleep(32 * time.Second)
	debug.FreeOSMemory()
	runtime.ReadMemStats(&settled)
	stacks := make([]byte, 1<<20)
	n := runtime.Stack(stacks, true)
	if n == len(stacks) {
		t.Fatal("goroutine snapshot was truncated")
	}
	stackText := string(stacks[:n])
	observers := 0
	for _, stack := range strings.Split(stackText, "\n\n") {
		if strings.Contains(stack, "github.com/sagernet/sing/common/observable.(*Observer[") && strings.Contains(stack, "]).process(") {
			observers++
		}
	}
	result := struct {
		Mode           string  `json:"mode"`
		Rounds         int     `json:"rounds"`
		WorkSeconds    float64 `json:"work_seconds"`
		ReloadSeconds  float64 `json:"reload_seconds"`
		AllocatedBytes uint64  `json:"allocated_bytes"`
		LiveBefore     uint64  `json:"live_before_bytes"`
		LiveSettled    uint64  `json:"live_settled_bytes"`
		AnyTLSWorkers  int     `json:"anytls_workers"`
		LogObservers   int     `json:"log_observers"`
	}{
		Mode: mode, Rounds: rounds, WorkSeconds: elapsed.Seconds(), ReloadSeconds: reloadTime.Seconds(),
		AllocatedBytes: afterWork.TotalAlloc - before.TotalAlloc, LiveBefore: before.HeapAlloc, LiveSettled: settled.HeapAlloc,
		AnyTLSWorkers: strings.Count(stackText, "github.com/anytls/sing-anytls/session.NewClient.func1("), LogObservers: observers,
	}
	if mode != "invalid-config" && result.AnyTLSWorkers != 10 {
		t.Errorf("settled AnyTLS workers = %d, want 10", result.AnyTLSWorkers)
	}
	line, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("MEMORY_BASELINE %s\n", line)
}
