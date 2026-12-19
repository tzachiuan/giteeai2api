package config

import (
	"fmt"
	"net/url"
)

func (c *Config) Validate() error {
	base, err := url.Parse(c.UpstreamBase)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return fmt.Errorf("UPSTREAM_BASE must be an absolute HTTP(S) URL without credentials, query or fragment")
	}
	if c.PublicBaseURL != "" {
		u, e := url.Parse(c.PublicBaseURL)
		if e != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("PUBLIC_BASE_URL must be an absolute HTTP(S) URL without credentials, query or fragment")
		}
	}
	if c.TokenConcurrency < 1 || c.MaxRetries < 0 || c.MaxRetries > 10 || c.DailyLimit < 0 {
		return fmt.Errorf("invalid token concurrency, retry count or daily budget")
	}
	if c.QueueTimeout <= 0 || c.UpstreamTimeout <= 0 || c.AsyncTaskTimeout <= 0 || c.AsyncPollInterval <= 0 {
		return fmt.Errorf("timeouts and poll interval must be positive")
	}
	if c.MaxSide < 256 || c.MaxSide > 4096 {
		return fmt.Errorf("MAX_SIDE must be between 256 and 4096")
	}
	if c.ImageTTL <= 0 || c.LogRetentionDays < 1 {
		return fmt.Errorf("retention must be positive")
	}
	return nil
}
