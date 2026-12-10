package app_test

import (
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type startupTransport func(*http.Request) (*http.Response, error)

func (f startupTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStartupWaitsForImmich(t *testing.T) {
	for _, path := range []string{pathVersion, pathKey, pathUser} {
		for _, refused := range []bool{true, false} {
			name := path + "/HTTP 503"
			if refused {
				name = path + "/connection refused"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				h := newHarness(t)
				var attempts atomic.Int32
				h.httpClient = &http.Client{Transport: startupTransport(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == path && attempts.Add(1) == 1 {
						if refused {
							return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
						}
						return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{"message":"starting"}`)), Header: make(http.Header)}, nil
					}
					return http.DefaultTransport.RoundTrip(r)
				})}
				h.start()
				h.poll()
				if attempts.Load() != 2 {
					t.Fatalf("requests=%d, want two in the same process", attempts.Load())
				}
				if waits := h.clock.Waits(); len(waits) != 1 || waits[0] != time.Second {
					t.Fatalf("retry waits=%v, want [1s]", waits)
				}
				if len(h.logLines("startup check failed")) != 0 {
					t.Fatal("transient unavailability must not become a startup failure")
				}
			})
		}
	}
}

func TestShutdownInterruptsImmichStartupWait(t *testing.T) {
	h := newHarness(t)
	h.env["IMMICH_URL"] = unreachableURL(t)
	h.clock.HoldWaits()
	h.start()
	h.waitFor("Immich startup wait", func() bool { return len(h.clock.Waits()) == 1 })
	if code := h.stop(); code != 0 {
		t.Fatalf("exit=%d, want clean shutdown", code)
	}
	if len(h.telegram.Calls()) != 0 {
		t.Fatal("Telegram must not be used before Immich is ready")
	}
}

func TestImmichStartupBackoffIsCapped(t *testing.T) {
	h := newHarness(t)
	var attempts atomic.Int32
	h.httpClient = &http.Client{Transport: startupTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == pathVersion && attempts.Add(1) <= 8 {
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{"message":"starting"}`)), Header: make(http.Header)}, nil
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	h.start()
	h.poll()
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second, 15 * time.Second, 15 * time.Second, 15 * time.Second}
	if got := h.clock.Waits(); !slices.Equal(got, want) {
		t.Fatalf("waits=%v, want %v", got, want)
	}
}

func TestMalformedImmichResponseFailsWithoutWaiting(t *testing.T) {
	h := newHarness(t)
	h.httpClient = &http.Client{Transport: startupTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("not JSON")), Header: make(http.Header)}, nil
	})}
	h.wantStartupFailure("decode response")
	if len(h.clock.Waits()) != 0 {
		t.Fatal("invalid responses must not be retried")
	}
}
