package upstream

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const safeDownloadTimeout = 60 * time.Second

// SafeDownload fetches an untrusted image URL. It never submits inference, uses
// upstream credentials, stores cookies, or reads proxy settings from the environment.
func SafeDownload(ctx context.Context, imageURL string, maxBytes int64) ([]byte, error) {
	d := safeDownloader{
		resolver: net.DefaultResolver,
		dial: (&net.Dialer{
			Timeout: 10 * time.Second,
		}).DialContext,
	}
	return d.download(ctx, imageURL, maxBytes)
}

// These dependencies are intentionally package-private: tests can exercise real
// HTTP on a local listener without exposing a configurable private-network bypass.
type downloadResolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type safeDownloader struct {
	resolver  downloadResolver
	dial      func(context.Context, string, string) (net.Conn, error)
	transport http.RoundTripper // only injected by tests; production builds its safe transport below
}

func (d *safeDownloader) download(ctx context.Context, imageURL string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return nil, errors.New("invalid download size limit")
	}
	ctx, cancel := context.WithTimeout(ctx, safeDownloadTimeout)
	defer cancel()
	u, err := parseDownloadURL(imageURL)
	if err != nil {
		return nil, err
	}
	if _, err := d.resolve(ctx, u.Hostname()); err != nil {
		return nil, err
	}
	tr := d.transport
	if tr == nil {
		transport := &http.Transport{
			Proxy:                  nil,
			DialContext:            d.safeDialContext,
			TLSHandshakeTimeout:    10 * time.Second,
			ResponseHeaderTimeout:  15 * time.Second,
			DisableCompression:     true,
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: 1 << 20,
		}
		defer transport.CloseIdleConnections()
		tr = transport
	}
	hc := &http.Client{
		Transport: tr,
		Timeout:   safeDownloadTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many image download redirects")
			}
			redirectURL, err := parseDownloadURL(req.URL.String())
			if err != nil {
				return err
			}
			if _, err := d.resolve(req.Context(), redirectURL.Hostname()); err != nil {
				return err
			}
			// Also strip automatically generated Referer: a signed original URL
			// must not leak its query credentials to a redirected host.
			req.Header = make(http.Header)
			req.Header.Set("Accept", "image/*")
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("invalid image download request")
	}
	req.Header.Set("Accept", "image/*")
	resp, err := hc.Do(req)
	if err != nil {
		// url.Error includes the complete URL, which may contain signed query
		// credentials. Keep the underlying cause without echoing those secrets.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("image download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("image download returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("image download exceeds %d bytes", maxBytes)
	}
	data, err := readLimited(resp.Body, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("cannot read image download: %w", err)
	}
	if len(data) == 0 {
		return nil, errors.New("image download is empty")
	}
	return data, nil
}

// parseDownloadURL performs only static validation: no DNS or HTTP is used.
func parseDownloadURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("invalid image URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.Host == "" || u.User != nil {
		return nil, errors.New("image URL must be HTTP(S) without userinfo")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || strings.Contains(host, "%") || host == "localhost" ||
		strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") || host == "home.arpa" || strings.HasSuffix(host, ".home.arpa") {
		return nil, errors.New("local image URL host is forbidden")
	}
	if ip, err := netip.ParseAddr(host); err == nil && !publicDownloadIP(ip) {
		return nil, errors.New("non-public image URL address is forbidden")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, errors.New("invalid image URL port")
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("invalid image URL port")
	}
	return u, nil
}

// Additional non-public/special-purpose ranges not all covered by IsPrivate or
// IsGlobalUnicast. Translation/tunneling ranges are excluded to prevent embedded
// private IPv4 addresses from bypassing the IPv6 checks.
var deniedDownloadPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var publicIPv6Prefix = netip.MustParsePrefix("2000::/3")

func publicDownloadIP(ip netip.Addr) bool {
	if !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
		return false
	}
	if ip.Is6() && !publicIPv6Prefix.Contains(ip) {
		return false
	}
	for _, prefix := range deniedDownloadPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func (d *safeDownloader) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if !publicDownloadIP(ip) {
			return nil, errors.New("non-public image address is forbidden")
		}
		return []netip.Addr{ip.Unmap()}, nil
	}
	ips, err := d.resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve image host: %w", err)
	}
	if len(ips) == 0 {
		return nil, errors.New("image host has no addresses")
	}
	// Validate the entire answer before dialing any address, including a safe
	// first answer followed by private IPv4, IPv6, or mapped IPv4 answers.
	for _, ip := range ips {
		if !publicDownloadIP(ip) {
			return nil, errors.New("image host resolves to a non-public address")
		}
	}
	return ips, nil
}

func (d *safeDownloader) safeDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, errors.New("unsupported image download network")
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("invalid image download address")
	}
	// Resolve again immediately before dialing, then connect only to validated
	// numeric IPs. The dialer cannot perform another lookup (DNS rebinding).
	ips, err := d.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, ip := range ips {
		ip = ip.Unmap()
		if (network == "tcp4" && !ip.Is4()) || (network == "tcp6" && !ip.Is6()) {
			continue
		}
		conn, err := d.dial(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if lastErr == nil {
		lastErr = errors.New("image host has no usable addresses")
	}
	return nil, lastErr
}
