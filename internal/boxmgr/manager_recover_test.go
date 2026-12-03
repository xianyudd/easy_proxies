package boxmgr

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/protocol/direct"
)

func TestNewBoxRecoverCancelsInstanceContext(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{
		{name: "close"},
		{name: "constructor failure", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const testType = "context-test-outbound"
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			registry := include.OutboundRegistry()
			var outboundCtx context.Context
			outbound.Register[struct{}](registry, testType, func(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, _ struct{}) (adapter.Outbound, error) {
				outboundCtx = ctx
				if tc.fail {
					return nil, errors.New("constructor failed")
				}
				return direct.NewOutbound(ctx, router, logger, tag, option.DirectOutboundOptions{})
			})
			ctx := box.Context(parent, include.InboundRegistry(), registry, include.EndpointRegistry(), include.DNSTransportRegistry(), include.ServiceRegistry())
			instance, err := newBoxRecover(box.Options{Context: ctx, Options: option.Options{
				Log:       &option.LogOptions{Disabled: true},
				Outbounds: []option.Outbound{{Type: testType, Tag: "test"}},
			}})
			if tc.fail {
				if err == nil || !strings.Contains(err.Error(), "constructor failed") {
					t.Fatalf("expected test constructor failure, got %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if outboundCtx == nil || outboundCtx.Err() != nil {
					t.Fatal("new instance has no active context")
				}
				if err := instance.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if outboundCtx == nil || !errors.Is(outboundCtx.Err(), context.Canceled) {
				t.Fatal("abandoned instance did not cancel its outbound context")
			}
			if parent.Err() != nil {
				t.Fatalf("abandoning an instance canceled the manager: %v", parent.Err())
			}
		})
	}
}

// TestCallWithBoxNew_ConvertsPanicToError covers the real recover path used by
// newBoxRecover: a panic during sing-box initialization must become an error
// instead of crashing the process. Malformed subscription nodes can make the
// sing-box library panic while formatting its own error (stringifying a
// *string); without the guard a single bad node crashes the whole service.
func TestCallWithBoxNew_ConvertsPanicToError(t *testing.T) {
	instance, err := callWithBoxNew(func() (*box.Box, error) {
		panic("unknown value")
	})
	if err == nil {
		t.Fatalf("expected error from panic, got nil")
	}
	if instance != nil {
		t.Fatalf("expected nil instance after panic, got %v", instance)
	}
	if !strings.Contains(err.Error(), "sing-box panicked during initialization") {
		t.Fatalf("unexpected error text: %v", err)
	}
}

func TestCallWithBoxNew_PassesThroughNormalError(t *testing.T) {
	sentinel := errors.New("boom")
	instance, err := callWithBoxNew(func() (*box.Box, error) {
		return nil, sentinel
	})
	if err != sentinel {
		t.Fatalf("expected sentinel error, got %v", err)
	}
	if instance != nil {
		t.Fatalf("expected nil instance, got %v", instance)
	}
}

func TestCallWithBoxNew_NoErrorOnSuccess(t *testing.T) {
	instance, err := callWithBoxNew(func() (*box.Box, error) {
		return nil, nil
	})
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if instance != nil {
		t.Fatalf("expected nil instance, got %v", instance)
	}
}
