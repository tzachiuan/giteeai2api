package upstream

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type resolverFunc func(context.Context, string, string) ([]netip.Addr, error)

func (f resolverFunc) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return f(ctx, network, host)
}

func publicMockResolver() downloadResolver {
	return resolverFunc(func(_ context.Context, network, _ string) ([]netip.Addr, error) {
		if network != "ip" {
			return nil, errors.New("must resolve both IP families")
		}
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	})
}

func TestPublicDownloadIP(t *testing.T) {
	for _, raw := range []string{
		"0.0.0.0", "0.1.2.3", "10.0.0.1", "100.64.0.1", "100.100.100.200",
		"127.0.0.1", "169.254.169.254", "172.16.0.1", "172.31.255.255",
		"192.168.1.1", "192.0.0.8", "192.0.2.1", "192.88.99.1", "198.18.0.1",
		"198.51.100.1", "203.0.113.1", "224.0.0.1", "239.255.255.255", "240.1.2.3", "255.255.255.255",
		"::", "::1", "fe80::1", "fe80::1%eth0", "fec0::1", "fc00::1", "fd00:ec2::254", "ff02::1",
		"::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:169.254.169.254",
		"::8.8.8.8", "64:ff9b::7f00:1", "64:ff9b:1::a00:1", "100::1",
		"2001::1", "2001:db8::1", "2002:7f00:1::1", "3fff::1",
	} {
		t.Run(raw, func(t *testing.T) {
			if publicDownloadIP(netip.MustParseAddr(raw)) {
				t.Fatal("accepted non-public address")
			}
		})
	}
	for _, raw := range []string{"8.8.8.8", "1.1.1.1", "172.15.255.255", "172.32.0.1", "93.184.216.34", "2606:4700:4700::1111", "2001:4860:4860::8888", "::ffff:8.8.8.8"} {
		if !publicDownloadIP(netip.MustParseAddr(raw)) {
			t.Errorf("rejected public address %s", raw)
		}
	}
	if publicDownloadIP(netip.Addr{}) {
		t.Fatal("accepted invalid address")
	}
}

func TestSafeDownloadRejectsUnsafeURLsBeforeHTTP(t *testing.T) {
	for _, raw := range []string{
		"", "/relative", "//cdn.example/a", "ftp://cdn.example/a", "file:///tmp/image", "data:image/png;base64,AAAA", "https:opaque",
		"http://user:mock@cdn.example/a", "http://user@cdn.example/a", "http://@cdn.example/a",
		"http://localhost/a", "http://localhost./a", "http://x.localhost/a", "http://x.local/a", "http://metadata.google.internal/a", "http://home.arpa/a",
		"http://127.0.0.1/a", "http://10.0.0.1/a", "http://169.254.169.254/a", "http://[::1]/a", "http://[::ffff:127.0.0.1]/a", "http://[fe80::1%25eth0]/a",
		"http://cdn.example:0/a", "http://cdn.example:65536/a", "http://cdn.example:bad/a", "http://cdn.example:/a", "http://%xx/a",
	} {
		t.Run(raw, func(t *testing.T) {
			d := safeDownloader{resolver: publicMockResolver(), transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				t.Error("unsafe URL reached HTTP transport")
				return nil, errors.New("unexpected HTTP")
			})}
			if _, err := d.download(context.Background(), raw, 1024); err == nil {
				t.Fatal("accepted unsafe URL")
			}
		})
	}
	// The exported production API cannot opt out of loopback protection.
	if _, err := SafeDownload(context.Background(), "http://127.0.0.1/a", 1024); err == nil {
		t.Fatal("production API permits loopback")
	}
}

func TestSafeDownloadChecksEveryDNSAnswer(t *testing.T) {
	for _, badIP := range []string{"127.0.0.1", "10.1.2.3", "169.254.169.254", "::1", "fd00::1", "::ffff:192.168.1.1", "224.0.0.1"} {
		t.Run(badIP, func(t *testing.T) {
			d := safeDownloader{
				resolver: resolverFunc(func(_ context.Context, network, host string) ([]netip.Addr, error) {
					if network != "ip" || host != "mixed.example" {
						t.Errorf("resolve %q %q", network, host)
					}
					return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr(badIP)}, nil
				}),
				transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					t.Error("HTTP reached mixed DNS result")
					return nil, errors.New("unexpected")
				}),
			}
			if _, err := d.download(context.Background(), "https://mixed.example/a", 1024); err == nil {
				t.Fatal("accepted mixed DNS answer")
			}
		})
	}
}

func TestSafeDownloadDNSFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		ips  []netip.Addr
		err  error
	}{
		{name: "no addresses"},
		{name: "DNS error", err: errors.New("DNS failed")},
		{name: "invalid address", ips: []netip.Addr{{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := safeDownloader{resolver: resolverFunc(func(context.Context, string, string) ([]netip.Addr, error) { return tc.ips, tc.err })}
			if _, err := d.download(context.Background(), "http://cdn.example/a", 1024); err == nil {
				t.Fatal("accepted invalid DNS response")
			}
		})
	}
}

func TestSafeDownloadBlocksDNSRebindingAtDial(t *testing.T) {
	var mu sync.Mutex
	lookups := 0
	var dials atomic.Int32
	d := safeDownloader{
		resolver: resolverFunc(func(context.Context, string, string) ([]netip.Addr, error) {
			mu.Lock()
			defer mu.Unlock()
			lookups++
			if lookups == 1 {
				return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}),
		dial: func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("unexpected actual dial")
		},
	}
	if _, err := d.download(context.Background(), "http://rebind.example/a", 1024); err == nil {
		t.Fatal("accepted DNS rebinding")
	}
	mu.Lock()
	gotLookups := lookups
	mu.Unlock()
	if gotLookups < 2 || dials.Load() != 0 {
		t.Fatalf("lookups=%d dials=%d", gotLookups, dials.Load())
	}
}

func TestSafeDialPinsNumericPublicAddresses(t *testing.T) {
	var endpoints []string
	d := safeDownloader{
		resolver: resolverFunc(func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("2606:4700:4700::1111")}, nil
		}),
		dial: func(_ context.Context, network, address string) (net.Conn, error) {
			if network != "tcp" {
				t.Errorf("network = %s", network)
			}
			endpoints = append(endpoints, address)
			return nil, errors.New("mock dial failed")
		},
	}
	if _, err := d.safeDialContext(context.Background(), "tcp", "cdn.example:443"); err == nil {
		t.Fatal("expected mock dial failure")
	}
	if len(endpoints) != 2 || endpoints[0] != "8.8.8.8:443" || endpoints[1] != "[2606:4700:4700::1111]:443" {
		t.Fatalf("dial endpoints = %v", endpoints)
	}
}

func TestSafeDownloadLocalMockNoProxyCredentialsOrReferer(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
		}
		for _, key := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Referer"} {
			if r.Header.Get(key) != "" {
				t.Errorf("credential/header leaked: %s", key)
			}
		}
		switch r.URL.Path {
		case "/start":
			w.Header().Set("Set-Cookie", "mock-cookie=secret; Path=/")
			http.Redirect(w, r, "http://other.example/next", http.StatusFound)
		case "/next":
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
		case "/final":
			io.WriteString(w, "mock-image")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer ts.Close()
	d := safeDownloader{
		resolver: publicMockResolver(),
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != "8.8.8.8:80" {
				t.Errorf("dial was not pinned to validated public address: %s", address)
			}
			// This test-only dial routes the validated public endpoint to a local mock.
			return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
		},
	}
	data, err := d.download(context.Background(), "http://cdn.example/start?signature=mock-secret", 64)
	if err != nil || string(data) != "mock-image" || requests.Load() != 3 {
		t.Fatalf("data=%q error=%v requests=%d", data, err, requests.Load())
	}
}

func TestSafeDownloadValidatesEveryRedirect(t *testing.T) {
	for _, redirect := range []string{"http://127.0.0.1/a", "http://[::1]/a", "http://169.254.169.254/a", "file:///tmp/a", "http://user:mock@cdn.example/a", "http://private.example/a"} {
		t.Run(redirect, func(t *testing.T) {
			calls := 0
			d := safeDownloader{
				resolver: resolverFunc(func(_ context.Context, _, host string) ([]netip.Addr, error) {
					if host == "private.example" {
						return []netip.Addr{netip.MustParseAddr("10.1.2.3")}, nil
					}
					return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
				}),
				transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					calls++
					r := mockResponse(302, io.NopCloser(strings.NewReader("redirect")))
					r.Header.Set("Location", redirect)
					return r, nil
				}),
			}
			if _, err := d.download(context.Background(), "http://cdn.example/start", 1024); err == nil || calls != 1 {
				t.Fatalf("error=%v requests=%d", err, calls)
			}
		})
	}
}

func TestSafeDownloadBoundsRedirects(t *testing.T) {
	calls := 0
	d := safeDownloader{resolver: publicMockResolver(), transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		calls++
		r := mockResponse(302, io.NopCloser(strings.NewReader("redirect")))
		r.Header.Set("Location", "http://cdn.example/loop")
		return r, nil
	})}
	if _, err := d.download(context.Background(), "http://cdn.example/loop", 1024); err == nil || calls != 10 {
		t.Fatalf("error=%v requests=%d", err, calls)
	}
}

type countingReader struct{ read int }

func (r *countingReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	r.read += len(p)
	return len(p), nil
}
func (*countingReader) Close() error { return nil }

func TestSafeDownloadSizeAndBodyErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    io.ReadCloser
		length  int64
		want    string
		wantErr bool
	}{
		{"exact limit", 200, io.NopCloser(strings.NewReader("12345")), -1, "12345", false},
		{"limit plus one", 200, io.NopCloser(strings.NewReader("123456")), -1, "", true},
		{"declared oversized", 200, failingReader{}, 6, "", true},
		{"empty", 200, io.NopCloser(strings.NewReader("")), -1, "", true},
		{"read failure", 200, failingReader{}, -1, "", true},
		{"not found", 404, io.NopCloser(strings.NewReader("missing")), -1, "", true},
		{"partial response", 206, io.NopCloser(strings.NewReader("123")), -1, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := safeDownloader{resolver: publicMockResolver(), transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				r := mockResponse(tc.status, tc.body)
				r.ContentLength = tc.length
				return r, nil
			})}
			got, err := d.download(context.Background(), "https://cdn.example/a", 5)
			if (err != nil) != tc.wantErr || string(got) != tc.want {
				t.Fatalf("data=%q error=%v", got, err)
			}
		})
	}
	reader := &countingReader{}
	d := safeDownloader{resolver: publicMockResolver(), transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) { return mockResponse(200, reader), nil })}
	if _, err := d.download(context.Background(), "http://cdn.example/a", 5); err == nil || reader.read != 6 {
		t.Fatalf("error=%v bytes read=%d", err, reader.read)
	}
}

func TestSafeDownloadInvalidLimitsAndCancellation(t *testing.T) {
	for _, limit := range []int64{0, -1, math.MaxInt64} {
		if _, err := (&safeDownloader{}).download(context.Background(), "http://cdn.example/a", limit); err == nil {
			t.Fatalf("accepted limit %d", limit)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	d := safeDownloader{resolver: publicMockResolver(), transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	if _, err := d.download(ctx, "https://cdn.example/a?signature=mock-secret", 1024); !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "mock-secret") {
		t.Fatalf("error=%v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	d = safeDownloader{resolver: resolverFunc(func(ctx context.Context, _, _ string) ([]netip.Addr, error) { return nil, ctx.Err() })}
	if _, err := d.download(ctx2, "https://cdn.example/a", 1024); !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v", err)
	}
}
