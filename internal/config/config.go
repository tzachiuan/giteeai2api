package config

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"time"
)

// CST 北京时间，用于每日额度重置与统计口径
var CST = time.FixedZone("CST", 8*3600)

// Config 全部来自环境变量或本地 .env 文件，见 .env.example
type Config struct {
	Addr              string
	DataDir           string
	AdminPassword     string
	APIKeys           []string
	UpstreamBase      string
	DefaultModel      string
	EditModel         string
	EditModels        []string
	AsyncEditModels   []string
	AsyncPollInterval time.Duration
	AsyncTaskTimeout  time.Duration
	ModelMap          map[string]string
	DailyLimit        int
	TokenConcurrency  int
	MaxRetries        int
	QueueTimeout      time.Duration
	UpstreamTimeout   time.Duration
	MaxSide           int
	UpscaleModels     []string
	UpscaleMaxSide    int
	DefaultSize       string
	QualitySteps      map[string]int
	DefaultNegative   string
	PublicBaseURL     string
	ImageTTL          time.Duration
	LogRetentionDays  int
}

func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if k != "" && os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
}

func Load() *Config {
	loadDotEnv(".env")
	def := env("DEFAULT_MODEL", "z-image-turbo")
	c := &Config{
		Addr:              env("ADDR", ":8080"),
		DataDir:           env("DATA_DIR", "./data"),
		AdminPassword:     env("ADMIN_PASSWORD", "admin123"),
		APIKeys:           splitList(env("API_KEYS", "")),
		UpstreamBase:      strings.TrimRight(env("UPSTREAM_BASE", "https://ai.gitee.com/v1"), "/"),
		DefaultModel:      def,
		EditModel:         env("EDIT_MODEL", "Qwen-Image-Edit-2511"),
		EditModels:        splitList(env("EDIT_MODELS", "")),
		AsyncEditModels:   splitList(env("ASYNC_EDIT_MODELS", "Qwen-Image-Edit-2511")),
		AsyncPollInterval: time.Duration(envInt("ASYNC_POLL_INTERVAL_SEC", 5)) * time.Second,
		AsyncTaskTimeout:  time.Duration(envInt("ASYNC_TASK_TIMEOUT_SEC", 300)) * time.Second,
		DailyLimit:        envInt("TOKEN_DAILY_LIMIT", 100),
		TokenConcurrency:  envInt("TOKEN_CONCURRENCY", 2),
		MaxRetries:        envInt("MAX_RETRIES", 3),
		QueueTimeout:      time.Duration(envInt("QUEUE_TIMEOUT_SEC", 60)) * time.Second,
		UpstreamTimeout:   time.Duration(envInt("UPSTREAM_TIMEOUT_SEC", 180)) * time.Second,
		MaxSide:           envInt("MAX_SIDE", 2048),
		UpscaleModels:     splitList(env("UPSCALE_MODELS", "Real-ESRGAN")),
		UpscaleMaxSide:    min(max(envInt("UPSCALE_MAX_SIDE", 4096), 4), 4096),
		DefaultSize:       env("DEFAULT_SIZE", "1024x1024"),
		DefaultNegative:   env("DEFAULT_NEGATIVE_PROMPT", ""),
		PublicBaseURL:     strings.TrimRight(env("PUBLIC_BASE_URL", ""), "/"),
		ImageTTL:          time.Duration(envInt("IMAGE_TTL_HOURS", 24)) * time.Hour,
		LogRetentionDays:  envInt("LOG_RETENTION_DAYS", 30),
	}
	// 默认不做任何模型名映射：请求里的 model 原样透传给上游。
	// 内置的 gpt-image-*/dall-e-* 别名映射已取消；如需恢复，在 MODEL_MAP 中显式配置，例如
	//   MODEL_MAP=gpt-image-2=z-image-turbo,dall-e-3=z-image-turbo
	c.ModelMap = map[string]string{}
	for _, kv := range splitList(env("MODEL_MAP", "")) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			c.ModelMap[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	c.QualitySteps = map[string]int{"low": 6, "medium": 9, "high": 12, "xhigh": 16, "max": 20}
	for _, kv := range splitList(env("QUALITY_STEPS", "")) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				c.QualitySteps[strings.TrimSpace(k)] = n
			}
		}
	}
	return c
}

func env(k, d string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(k))); err == nil {
		return v
	}
	return d
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' || r == ';' }) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// IsAsyncEditModel 判断模型是否走异步任务改图接口（/v1/async/images/edits）
func (c *Config) IsAsyncEditModel(m string) bool { return contains(c.AsyncEditModels, m) }

// IsEditModel 判断模型是否为改图模型（不参与文生图）
func (c *Config) IsEditModel(m string) bool {
	target := c.ResolveModel(m)
	return c.IsAsyncEditModel(target) || contains(c.EditModels, target) || IsUpscaleName(target)
}

// ResolveModel resolves one configured alias consistently for capability routing.
func (c *Config) ResolveModel(m string) string {
	if target, ok := c.ModelMap[m]; ok {
		return target
	}
	return m
}

// IsUpscaleName also recognizes the upstream case-insensitive namespaced form.
func IsUpscaleName(m string) bool {
	parts := strings.Split(strings.TrimSpace(m), "/")
	return strings.EqualFold(parts[len(parts)-1], "Real-ESRGAN")
}

func (c *Config) IsUpscaleModel(m string) bool {
	if !IsUpscaleName(c.ResolveModel(m)) {
		return false
	}
	for _, enabled := range c.UpscaleModels {
		if IsUpscaleName(enabled) {
			return true
		}
	}
	return false
}

// UpscaleOutputSide is a hard safety boundary, even for programmatic Config values.
func (c *Config) UpscaleOutputSide() int {
	if c.UpscaleMaxSide <= 0 {
		return 4096
	}
	return min(max(c.UpscaleMaxSide, 4), 4096)
}
