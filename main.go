// llm-retry-gateway — 本地 LLM 429 重试代理网关（单文件、Go 标准库 only）。
//
// Agent 把 OpenAI 兼容 base URL 指向 http://127.0.0.1:18888/https://upstream.host/v1，
// 网关剥离前缀后转发到真实上游；/chat/completions、/responses、/messages 三个端点
// （/chat/completions 为主，后两个按需）的 429 无限重试，
// 网关层 5xx（502/503/504 + Cloudflare 52x）与网络层错误共用 max5xxRetries 重试（-1 = 无限）。
// 另可按 requestRules 改写命中请求的 JSON 请求体顶层字段与请求头。
package main

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	mrand "math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ---------------------------------------------------------------------------
// 2. 常量
// ---------------------------------------------------------------------------

const max429BodyBytes = 64 << 10 // 65536，429 分类 / 5xx HTML 检测共用的响应体读取上限，与 maxBodyBytes 解耦

// retryPathSuffixes 列出走「缓冲请求体 → 429/5xx 重试 → HTML 包装」的端点：
// OpenAI /chat/completions、/responses，Anthropic /messages。其余路径直接透传。
var retryPathSuffixes = []string{"/chat/completions", "/responses", "/messages"}

// isRetryPath 按路径后缀判定；尾部斜杠忽略（/v1/chat/completions/ 也算），
// 转发给上游的路径本身不变。
func isRetryPath(path string) bool {
	path = strings.TrimSuffix(path, "/")
	for _, s := range retryPathSuffixes {
		if strings.HasSuffix(path, s) {
			return true
		}
	}
	return false
}

var hopByHopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade", "Proxy-Connection",
}

const (
	errMsgHTTPNotAllowed = "http upstream not allowed; set allowHttp: true to enable"
	errMsgBodyTooLarge   = "request body too large"
)

// gatewayError 携带 HTTP 状态码，避免引入 errors 包（§1 的 import 白名单不含它）。
type gatewayError struct {
	code int
	msg  string
}

func (e *gatewayError) Error() string { return e.msg }

var errHTTPNotAllowed = &gatewayError{code: http.StatusBadRequest, msg: errMsgHTTPNotAllowed}

func errForbidden(host string) error {
	return &gatewayError{code: http.StatusForbidden, msg: "upstream host not allowed: " + host}
}

// ---------------------------------------------------------------------------
// 3. 类型
// ---------------------------------------------------------------------------

type RampConfig struct {
	DelaysMs    []int   `json:"delaysMs"`
	JitterRatio float64 `json:"jitterRatio"`
}

// RequestRule 是一条配置驱动的请求改写规则：match 命中后，把 setBody 的顶层键
// 覆盖进 JSON 请求体、把 setHeaders 的键值 Set 进上游请求头。只改发往上游的请求，
// 不改上游响应；规则本身在启动时全量校验，运行期不会因配置问题中断转发。
type RequestRule struct {
	Name       string                     `json:"name"`
	Match      RuleMatch                  `json:"match"`
	SetBody    map[string]json.RawMessage `json:"setBody"`
	SetHeaders map[string]string          `json:"setHeaders"`
}

// RuleMatch 的字段都是「写了才限制」；upstreamHost 与 path 至少写一个，
// 防止一条空 match 把所有请求都改写。
type RuleMatch struct {
	UpstreamHost string `json:"upstreamHost"`
	Path         string `json:"path"`
	PathMatch    string `json:"pathMatch"` // exact（默认）/ prefix / suffix
	Method       string `json:"method"`
}

type Config struct {
	Listen                   string     `json:"listen"`
	AllowHttp                bool       `json:"allowHttp"`
	AllowedUpstreamHosts     []string   `json:"allowedUpstreamHosts"`
	MaxBodyBytes             int        `json:"maxBodyBytes"`
	LogLevel                 string     `json:"logLevel"`
	NormalRamp               RampConfig `json:"normalRamp"`
	AmbiguousRamp            RampConfig `json:"ambiguousRamp"`
	RetryAfterCapRatio       int        `json:"retryAfterCapRatio"`
	ResponseHeaderTimeoutSec int        `json:"responseHeaderTimeoutSec"`
	// NonStreamResponseHeaderTimeoutSec 用于非流式请求：响应头要等整段回答生成完才出，
	// 需要比流式长得多的上限；0 = 不设上限（只受客户端超时约束）。
	NonStreamResponseHeaderTimeoutSec int  `json:"nonStreamResponseHeaderTimeoutSec"`
	SmallRetryAfterFixed              bool `json:"smallRetryAfterFixed"`
	// Max5xxRetries 是 5xx 状态与网络层错误（连接重置 / DNS / EOF / HTTP2 流错误等）
	// 共用的重试预算；0 = 两者都不重试，-1 = 无限重试（直到成功或客户端断开）。
	Max5xxRetries          int      `json:"max5xxRetries"`
	QuotaExhaustedPatterns []string `json:"quotaExhaustedPatterns"`
	RateLimitPatterns      []string `json:"rateLimitPatterns"`
	// RequestRules 按上游 host + 路径 + 方法匹配，命中后改写请求体顶层字段 / 请求头；
	// 未命中的请求保持原样转发（透传路径仍是零缓冲流式转发）。
	RequestRules []RequestRule `json:"requestRules"`
}

type Classification int

const (
	ClassRateLimit Classification = iota
	ClassAmbiguousQuota
	ClassQuotaExhausted
	ClassUnclassified
)

func (c Classification) String() string {
	switch c {
	case ClassRateLimit:
		return "rate_limit"
	case ClassAmbiguousQuota:
		return "ambiguous_quota"
	case ClassQuotaExhausted:
		return "quota_exhausted"
	default:
		return "unclassified"
	}
}

type LogLevel int

const (
	LevelDebug LogLevel = iota
	LevelInfo
	LevelWarn
	LevelError
)

type Logger struct{ level LogLevel }

func (l *Logger) Debug(f string, a ...any) {
	if l.level <= LevelDebug {
		log.Printf("[DEBUG] "+f, a...)
	}
}
func (l *Logger) Info(f string, a ...any) {
	if l.level <= LevelInfo {
		log.Printf("[INFO]  "+f, a...)
	}
}
func (l *Logger) Warn(f string, a ...any) {
	if l.level <= LevelWarn {
		log.Printf("[WARN]  "+f, a...)
	}
}
func (l *Logger) Error(f string, a ...any) {
	if l.level <= LevelError {
		log.Printf("[ERROR] "+f, a...)
	}
}

// levelFromString 解析 logLevel 配置值；ok=false 表示非法。合法值集合只在此维护：
// parseLogLevel 对非法值回退 LevelInfo，validateConfig 据此启动报错。
func levelFromString(s string) (LogLevel, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return LevelDebug, true
	case "info":
		return LevelInfo, true
	case "warn":
		return LevelWarn, true
	case "error":
		return LevelError, true
	default:
		return LevelInfo, false
	}
}

func parseLogLevel(s string) LogLevel {
	level, _ := levelFromString(s)
	return level
}

// ---------------------------------------------------------------------------
// 4. HTTP client 构造。流式 / 非流式各一个 client（只差 ResponseHeaderTimeout），
//    main() 构造后经参数传递给 handle / handleChat / handlePassthrough / forwardWithRetry，
//    无包级变量。
// ---------------------------------------------------------------------------

// upstreamClients 按请求是否流式选用：
//   - stream：响应头秒回，可用较短的 ResponseHeaderTimeoutSec 兜底「建连后上游不吭声」；
//   - nonStream：响应头要等整段生成完才出，用 NonStreamResponseHeaderTimeoutSec，
//     否则思考超过 2 分钟的长回答会被误杀成 502。
type upstreamClients struct {
	stream, nonStream *http.Client
}

func newUpstreamClients(streamHeaderTimeout, nonStreamHeaderTimeout time.Duration) *upstreamClients {
	return &upstreamClients{
		stream:    newHTTPClient(streamHeaderTimeout),
		nonStream: newHTTPClient(nonStreamHeaderTimeout),
	}
}

func newHTTPClient(respHeaderTimeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = respHeaderTimeout
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// ---------------------------------------------------------------------------
// 5. main / 配置
// ---------------------------------------------------------------------------

func defaultConfig() *Config {
	return &Config{
		Listen:               "127.0.0.1:18888",
		AllowHttp:            false,
		AllowedUpstreamHosts: []string{},
		MaxBodyBytes:         16 << 20, // 16MB：带图 / base64 / 超长上下文的请求远超旧的 256KB
		LogLevel:             "info",
		NormalRamp: RampConfig{
			DelaysMs:    []int{2000, 2000, 3000, 3000, 3000, 4500, 4500, 6750, 10000},
			JitterRatio: 0.25,
		},
		AmbiguousRamp: RampConfig{
			DelaysMs:    []int{4000, 6000, 9000, 13500, 20250, 30000},
			JitterRatio: 0.25,
		},
		RetryAfterCapRatio:                4,
		ResponseHeaderTimeoutSec:          120,
		NonStreamResponseHeaderTimeoutSec: 600, // 与 openai SDK 默认整请求超时 600s 对齐
		SmallRetryAfterFixed:              false,
		Max5xxRetries:                     0, // 默认不重试 5xx / 网络错误
		QuotaExhaustedPatterns: []string{
			"credit_balance_exhausted",
			"organization_usage_limit_exceeded",
			"organization_spend_limit_exceeded",
			"project_spend_limit_exceeded",
			"daily usage limit exceeded",
		},
		RateLimitPatterns: []string{
			"rate_limit_exceeded",
			"token_rate_limit_exceeded",
			"ip_rate_limit_exceeded",
			"concurrency_rate_limit_exceeded",
			"tpm exhausted",
			"rpm exhausted",
		},
	}
}

func loadConfig(path string) (*Config, error) {
	cfg := defaultConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read config %q: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // 键名拼错直接启动失败，与「不静默回退默认值」的设计一致
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("invalid config %q: %w", path, err)
	}

	if v := os.Getenv("LISTEN"); v != "" {
		cfg.Listen = v
	}
	if v := os.Getenv("LOG_LEVEL"); v != "" {
		cfg.LogLevel = v
	}

	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func validateConfig(cfg *Config) error {
	host, _, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", cfg.Listen, err)
	}
	if !isLoopbackHost(host) {
		return fmt.Errorf("listen host %q is not loopback: only 127.0.0.1 / ::1 / localhost allowed", host)
	}
	if cfg.MaxBodyBytes < 1024 {
		return fmt.Errorf("maxBodyBytes must be >= 1024, got %d", cfg.MaxBodyBytes)
	}
	if cfg.RetryAfterCapRatio < 1 {
		return fmt.Errorf("retryAfterCapRatio must be >= 1, got %d", cfg.RetryAfterCapRatio)
	}
	if cfg.ResponseHeaderTimeoutSec < 1 {
		return fmt.Errorf("responseHeaderTimeoutSec must be >= 1, got %d", cfg.ResponseHeaderTimeoutSec)
	}
	if cfg.NonStreamResponseHeaderTimeoutSec < 0 {
		return fmt.Errorf("nonStreamResponseHeaderTimeoutSec must be >= 0 (0 = unlimited), got %d", cfg.NonStreamResponseHeaderTimeoutSec)
	}
	if cfg.Max5xxRetries < -1 {
		return fmt.Errorf("max5xxRetries must be >= -1 (-1 = unlimited), got %d", cfg.Max5xxRetries)
	}
	if _, ok := levelFromString(cfg.LogLevel); !ok {
		return fmt.Errorf("logLevel must be debug/info/warn/error, got %q", cfg.LogLevel)
	}
	for i, h := range cfg.AllowedUpstreamHosts {
		if !validBareHostname(h) {
			// 「https://api.example.com」这类条目经 normalizeHost 会归一成 "https"，
			// 静默变成永不匹配的死规则，故启动即拒收。
			return fmt.Errorf("allowedUpstreamHosts[%d] %q must be a bare hostname (no scheme or path)", i, h)
		}
	}
	for name, ramp := range map[string]RampConfig{
		"normalRamp":    cfg.NormalRamp,
		"ambiguousRamp": cfg.AmbiguousRamp,
	} {
		if len(ramp.DelaysMs) == 0 {
			return fmt.Errorf("%s.delaysMs must not be empty", name)
		}
		for _, v := range ramp.DelaysMs {
			if v <= 0 {
				return fmt.Errorf("%s.delaysMs values must be > 0, got %d", name, v)
			}
		}
		if ramp.JitterRatio < 0 || ramp.JitterRatio > 1 {
			return fmt.Errorf("%s.jitterRatio must be in [0,1], got %v", name, ramp.JitterRatio)
		}
	}
	if err := validateRequestRules(cfg.RequestRules); err != nil {
		return err
	}
	return nil
}

// validBareHostname 判定 host 是否为不带 scheme / 路径的裸主机名；
// allowedUpstreamHosts 与 requestRules.match.upstreamHost 共用同一口径。
func validBareHostname(h string) bool {
	t := strings.TrimSpace(h)
	return t != "" && !strings.Contains(t, "://") && !strings.Contains(t, "/")
}

// forbiddenRuleHeaders 是规则不得注入的请求头：前三个由 net/http 按 body 自动计算，
// 注入会与真实 body 长度冲突；Accept-Encoding 在重试路径会被网关删除（网关要拿明文做
// 分类），注入了也不生效；其余是逐跳头，代理不得转发。
var forbiddenRuleHeaders = map[string]bool{
	"Host":              true,
	"Content-Length":    true,
	"Transfer-Encoding": true,
	"Connection":        true,
	"Proxy-Connection":  true,
	"Expect":            true,
	"Accept-Encoding":   true,
}

// validRuleName 限制规则名只能由字母数字与 . _ - 组成：规则名会进 key=value 日志，
// 含空格/引号会破坏日志解析，也便于在 config 里肉眼定位。
func validRuleName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// validHeaderName 按 RFC 7230 token 字符集校验（tchar = 字母数字与 !#$%&'*+-.^_`|~）。
// 名字里混入空格、冒号或非 ASCII 会让 net/http 在发请求时才报错（502），故启动即拦。
func validHeaderName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// validateRequestRules 在启动时把「运行期会静默失效」的规则拦下来：空名/重名、空 match、
// 非法 pathMatch、非法 JSON 值、注入传输层头。错误前缀 requestRules[i] 便于定位。
func validateRequestRules(rules []RequestRule) error {
	seen := make(map[string]bool, len(rules))
	for i, rule := range rules {
		prefix := fmt.Sprintf("requestRules[%d]", i)
		if !validRuleName(rule.Name) {
			return fmt.Errorf("%s.name %q must be non-empty and contain only letters, digits, '.', '_' or '-'", prefix, rule.Name)
		}
		if seen[rule.Name] {
			return fmt.Errorf("%s.name %q is duplicated", prefix, rule.Name)
		}
		seen[rule.Name] = true

		if rule.Match.UpstreamHost == "" && rule.Match.Path == "" {
			return fmt.Errorf("%s.match must set upstreamHost or path", prefix)
		}
		if h := rule.Match.UpstreamHost; h != "" && !validBareHostname(h) {
			return fmt.Errorf("%s.match.upstreamHost %q must be a bare hostname (no scheme or path)", prefix, h)
		}
		if p := rule.Match.Path; p != "" {
			if !strings.HasPrefix(p, "/") {
				return fmt.Errorf("%s.match.path %q must start with '/'", prefix, p)
			}
			switch rule.Match.PathMatch {
			case "", "exact", "prefix", "suffix":
			default:
				return fmt.Errorf("%s.match.pathMatch must be exact/prefix/suffix, got %q", prefix, rule.Match.PathMatch)
			}
		} else if rule.Match.PathMatch != "" {
			return fmt.Errorf("%s.match.pathMatch requires match.path", prefix)
		}
		if m := rule.Match.Method; strings.ContainsAny(m, " \t\r\n") {
			return fmt.Errorf("%s.match.method %q must not contain whitespace", prefix, m)
		}
		if len(rule.SetBody) == 0 && len(rule.SetHeaders) == 0 {
			return fmt.Errorf("%s must set setBody or setHeaders", prefix)
		}
		for k, v := range rule.SetBody {
			if strings.TrimSpace(k) == "" {
				return fmt.Errorf("%s.setBody has an empty key", prefix)
			}
			if !json.Valid(v) {
				return fmt.Errorf("%s.setBody[%q] is not valid JSON", prefix, k)
			}
		}
		seenHeaders := make(map[string]bool, len(rule.SetHeaders))
		for name, value := range rule.SetHeaders {
			if !validHeaderName(name) {
				return fmt.Errorf("%s.setHeaders has an invalid header name %q", prefix, name)
			}
			if strings.ContainsAny(value, "\r\n") {
				// CR/LF 会让 net/http 拒绝写请求（502），也可能是头注入尝试。
				return fmt.Errorf("%s.setHeaders[%q] must not contain CR/LF", prefix, name)
			}
			canonical := http.CanonicalHeaderKey(name)
			if seenHeaders[canonical] {
				// 大小写不同的同名头会落到同一个 canonical key，最终谁生效取决于 map 遍历顺序。
				return fmt.Errorf("%s.setHeaders has duplicate header %q (case-insensitive)", prefix, name)
			}
			seenHeaders[canonical] = true
			if forbiddenRuleHeaders[canonical] {
				return fmt.Errorf("%s.setHeaders must not inject %q (computed or hop-by-hop header)", prefix, name)
			}
		}
	}
	return nil
}

func main() {
	configPath := flag.String("config", "config.json", "path to config file (relative to CWD)")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	logger := &Logger{level: parseLogLevel(cfg.LogLevel)}

	if len(cfg.AllowedUpstreamHosts) == 0 {
		logger.Warn("allowedUpstreamHosts is empty; gateway will forward to ANY host including internal network. Set it to a whitelist if this machine is shared.")
	}

	streamHeaderTimeout := time.Duration(cfg.ResponseHeaderTimeoutSec) * time.Second
	nonStreamHeaderTimeout := time.Duration(cfg.NonStreamResponseHeaderTimeoutSec) * time.Second

	// 按配置构造上游 client，经参数传递给各 handler，不使用包级变量。
	clients := newUpstreamClients(streamHeaderTimeout, nonStreamHeaderTimeout)
	logger.Info("response_header_timeout stream=%s non_stream=%s", streamHeaderTimeout, nonStreamHeaderTimeout)

	srv := &http.Server{
		Addr: cfg.Listen,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handle(w, r, cfg, logger, clients)
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening on %s", cfg.Listen)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		logger.Info("received signal %v, shutting down...", sig)
	case err := <-errCh:
		log.Printf("server error: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("shutdown error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// 6. 请求处理
// ---------------------------------------------------------------------------

func handle(w http.ResponseWriter, r *http.Request, cfg *Config, logger *Logger, clients *upstreamClients) {
	// Host 校验（防 DNS rebinding）：恶意页面能把域名 DNS 指到 127.0.0.1 让请求到达网关，
	// 但浏览器禁止 JS 伪造 Host 头——非回环 Host 必是 rebinding/伪造，直接拒收。
	if !isLoopbackHost(r.Host) {
		msg := fmt.Sprintf("untrusted request host %q; possible DNS rebinding, rejected", r.Host)
		logger.Warn("%s", msg)
		writeJSONError(w, http.StatusMisdirectedRequest, msg)
		return
	}
	u, err := extractUpstreamURL(r, cfg)
	if err != nil {
		if ge, ok := err.(*gatewayError); ok {
			writeJSONError(w, ge.code, ge.msg)
		} else {
			writeJSONError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	if isRetryPath(u.Path) {
		handleChat(w, r, u, cfg, logger, clients)
	} else {
		handlePassthrough(w, r, u, cfg, logger, clients.stream)
	}
}

func extractUpstreamURL(r *http.Request, cfg *Config) (*url.URL, error) {
	// 优先原始 RequestURI（保留 // 与字面 :）；HTTP/2 下 RequestURI 为空，回退 EscapedPath 拼上 RawQuery。
	raw := r.RequestURI
	if raw == "" {
		raw = r.URL.EscapedPath()
		if r.URL.RawQuery != "" {
			raw += "?" + r.URL.RawQuery
		}
	}

	switch {
	case strings.HasPrefix(raw, "/https://"):
	case strings.HasPrefix(raw, "/http://"):
		if !cfg.AllowHttp {
			return nil, errHTTPNotAllowed
		}
	default:
		return nil, fmt.Errorf("missing upstream URL, expected path like /https://host/v1/...")
	}

	// 剥掉首个 / 得到完整上游 URL（query 原样保留），交 url.Parse 拆解。
	u, err := url.Parse(raw[1:])
	if err != nil {
		return nil, err
	}
	if u.Host == "" {
		return nil, fmt.Errorf("missing host in upstream URL")
	}

	if len(cfg.AllowedUpstreamHosts) > 0 {
		host := normalizeHost(u.Hostname())
		allowed := false
		for _, h := range cfg.AllowedUpstreamHosts {
			if host == normalizeHost(h) {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, errForbidden(u.Hostname())
		}
	}
	return u, nil
}

func normalizeHost(h string) string {
	h = strings.TrimSpace(strings.ToLower(h))
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.Trim(h, "[]")
	return strings.TrimSuffix(h, ".")
}

// isLoopbackHost 判断 Host 头是否指向本机（回环三兄弟，端口可任意）。
// 与 validateConfig 的 listen 校验语义一致，但放行整个回环组，
// 避免「listen 配 127.0.0.1 而客户端用 localhost」的误杀。
func isLoopbackHost(h string) bool {
	return slices.Contains([]string{"127.0.0.1", "::1", "localhost"}, normalizeHost(h))
}

// isStreamRequest 按请求体的 "stream": true 判定——OpenAI（/chat/completions、/responses）
// 与 Anthropic（/messages）字段名一致。解析失败 / 字段缺省按非流式处理（拿更长的超时，只会更安全）。
func isStreamRequest(body []byte) bool {
	var v struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &v)
	return v.Stream
}

// matchRules 返回按配置顺序命中的所有规则；host 经 normalizeHost 归一（大小写/端口/尾点），
// path 大小写敏感，method 大小写不敏感。match 里的空字段表示不限制。
func matchRules(rules []RequestRule, host, path, method string) []*RequestRule {
	host = normalizeHost(host)
	var matched []*RequestRule
	for i := range rules {
		rule := &rules[i]
		if h := rule.Match.UpstreamHost; h != "" && normalizeHost(h) != host {
			continue
		}
		if p := rule.Match.Path; p != "" {
			switch rule.Match.PathMatch {
			case "prefix":
				if !strings.HasPrefix(path, p) {
					continue
				}
			case "suffix":
				if !strings.HasSuffix(path, p) {
					continue
				}
			default: // exact
				if path != p {
					continue
				}
			}
		}
		if m := rule.Match.Method; m != "" && !strings.EqualFold(m, method) {
			continue
		}
		matched = append(matched, rule)
	}
	return matched
}

// rulesNeedBody 判断命中规则里是否有需要改请求体的：只注入请求头的规则
// 可以让透传路径保持零缓冲转发。
func rulesNeedBody(rules []*RequestRule) bool {
	for _, rule := range rules {
		if len(rule.SetBody) > 0 {
			return true
		}
	}
	return false
}

// rewriteBody 把命中规则的 setBody 顶层键覆盖进 JSON 对象并重新编码；键序会按
// json.Marshal 的字典序重排、空白被压缩，仅影响命中的请求。body 不是 JSON 对象
// （数组 / 字符串 / 非法 JSON）时返回错误，由调用方保留原 body 继续转发。
func rewriteBody(body []byte, rules []*RequestRule) ([]byte, int, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body, 0, err
	}
	if obj == nil { // body 为字面量 null：当作空对象处理
		obj = make(map[string]json.RawMessage)
	}
	injected := 0
	for _, rule := range rules {
		for k, v := range rule.SetBody {
			obj[k] = v
			injected++
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return body, 0, err
	}
	return out, injected, nil
}

// applyBodyRules 把命中规则的 setBody 应用到已缓冲的 body；改写失败只记 Warn 并
// 返回原 body（ok=false），调用方据此保持原样转发、不更新 ContentLength。
func applyBodyRules(body []byte, rules []*RequestRule, logger *Logger, reqID string) ([]byte, int, bool) {
	out, injected, err := rewriteBody(body, rules)
	if err != nil {
		logger.Warn("req=%s rewrite body skipped: %v", reqID, err)
		return body, 0, false
	}
	return out, injected, true
}

// applyRuleHeaders 用 Set 覆盖写入规则头：同名头只保留规则值，重复执行结果不变。
// 必须在 prepareUpstreamHeader 之后调用，否则逐跳头清理会删掉注入项。
func applyRuleHeaders(h http.Header, rules []*RequestRule) int {
	n := 0
	for _, rule := range rules {
		for k, v := range rule.SetHeaders {
			h.Set(k, v)
			n++
		}
	}
	return n
}

// ruleNames 拼接规则名用于日志（名字字符集不含逗号，join 后无歧义）。
func ruleNames(rules []*RequestRule) string {
	names := make([]string, 0, len(rules))
	for _, rule := range rules {
		names = append(names, rule.Name)
	}
	return strings.Join(names, ",")
}

func handleChat(w http.ResponseWriter, r *http.Request, u *url.URL, cfg *Config, logger *Logger, clients *upstreamClients) {
	ctx := r.Context()
	reqID := newRequestID()

	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, int64(cfg.MaxBodyBytes)+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(bodyBytes) > cfg.MaxBodyBytes {
		// 排空最多 1MB 剩余 body，让客户端发完并读到 413（否则客户端可能先收到连接重置）；
		// 超过 1MB 的超大 body 仍会触发 RST，可接受。
		_, _ = io.CopyN(io.Discard, r.Body, 1<<20)
		writeJSONError(w, http.StatusRequestEntityTooLarge, errMsgBodyTooLarge)
		return
	}

	// 命中规则才改写：body 已缓冲，直接覆盖顶层键；headers 先 Clone 再注入，
	// 不污染客户端请求头 map。重试循环复用改写后的 body，注入只发生一次。
	rules := matchRules(cfg.RequestRules, u.Hostname(), u.Path, r.Method)
	header := r.Header
	bodyKeys, headerKeys := 0, 0
	if len(rules) > 0 {
		if rulesNeedBody(rules) {
			bodyBytes, bodyKeys, _ = applyBodyRules(bodyBytes, rules, logger, reqID)
		}
		header = r.Header.Clone()
		headerKeys = applyRuleHeaders(header, rules)
		logger.Info("req=%s rule=%q body_keys=%d header_keys=%d", reqID, ruleNames(rules), bodyKeys, headerKeys)
	}

	client := clients.stream
	if !isStreamRequest(bodyBytes) {
		client = clients.nonStream
	}
	resp, err := forwardWithRetry(ctx, u.String(), bodyBytes, header, cfg, logger, reqID, client)
	if err != nil {
		writeUpstreamFailure(w, ctx, err)
		return
	}
	defer resp.Body.Close()

	streamResponse(ctx, w, resp, logger, reqID)
}

func handlePassthrough(w http.ResponseWriter, r *http.Request, u *url.URL, cfg *Config, logger *Logger, client *http.Client) {
	ctx := r.Context()
	reqID := newRequestID()

	rules := matchRules(cfg.RequestRules, u.Hostname(), u.Path, r.Method)
	body := io.Reader(r.Body)
	contentLength := r.ContentLength
	bodyKeys, headerKeys := 0, 0
	if rulesNeedBody(rules) {
		// 只有命中且要改 body 才缓冲；未命中的请求仍是零缓冲流式转发。
		buf, err := io.ReadAll(io.LimitReader(r.Body, int64(cfg.MaxBodyBytes)+1))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if len(buf) > cfg.MaxBodyBytes {
			// 超限不注入、原样转发：已读前缀拼回剩余流，不因规则把大请求打坏。
			logger.Warn("req=%s rewrite body skipped: exceeds maxBodyBytes (%d)", reqID, cfg.MaxBodyBytes)
			body = io.MultiReader(bytes.NewReader(buf), r.Body)
		} else {
			rewritten, n, ok := applyBodyRules(buf, rules, logger, reqID)
			body = bytes.NewReader(rewritten)
			bodyKeys = n
			if ok {
				contentLength = int64(len(rewritten))
			}
		}
	}

	req, err := http.NewRequestWithContext(ctx, r.Method, u.String(), body)
	if err != nil {
		writeUpstreamFailure(w, ctx, err)
		return
	}
	req.ContentLength = contentLength // 显式设置，避免请求体退化成 chunked

	prepareUpstreamHeader(req.Header, r.Header)
	if len(rules) > 0 {
		// 注入放在 prepareUpstreamHeader 之后，避免逐跳头清理把规则头删掉。
		headerKeys = applyRuleHeaders(req.Header, rules)
		logger.Info("req=%s rule=%q body_keys=%d header_keys=%d", reqID, ruleNames(rules), bodyKeys, headerKeys)
	}

	resp, err := client.Do(req)
	if err != nil {
		writeUpstreamFailure(w, ctx, err)
		return
	}
	defer resp.Body.Close()

	streamResponse(ctx, w, resp, logger, reqID)
}

// writeUpstreamFailure 透传 / 重试两条路径共用的上游失败出口：客户端已断（ctx 取消）
// 不写任何响应、静默返回；否则回 502。刻意不带 X-Should-Retry——网关已用尽重试预算
// 仍然失败，SDK 自己的 max_retries 是最后的兜底。
func writeUpstreamFailure(w http.ResponseWriter, ctx context.Context, err error) {
	if ctx.Err() != nil {
		return // 客户端已断，不写任何响应
	}
	writeJSONError(w, http.StatusBadGateway, "upstream request failed: "+err.Error())
}

// ---------------------------------------------------------------------------
// 7. 重试循环
// ---------------------------------------------------------------------------

// isGatewayFailure 判定「链路层/网关层故障」：502/503/504（标准网关错误）
// + Cloudflare 52x 家族 520–526（非 RFC 标准码，Go 标准库无对应常量；
// 其中 524「源站响应超时」语义同 504）。
// 共同点：请求未到达应用、或响应未消费任何字节，重放 POST 安全；错误页必为 HTML。
// 应用层故障（500 等）不在其列——重试确定性的 bug 毫无意义，保持原样透传。
func isGatewayFailure(code int) bool {
	switch code {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return code >= 520 && code <= 526
}

// readBodySnippet 读取 429 / 5xx 响应体的截断副本（上限 max429BodyBytes），供 429 分类
// 与 5xx HTML 检测共用；读体中断时副本可能缺关键 pattern，留痕便于排障。读完即关 body。
func readBodySnippet(resp *http.Response, logger *Logger, reqID string, attempt int) ([]byte, bool) {
	snippet, truncated, err := readLimited(resp.Body, max429BodyBytes)
	if err != nil {
		logger.Warn("req=%s attempt=%d upstream body read error: %v", reqID, attempt, err)
	}
	resp.Body.Close()
	return snippet, truncated
}

// forwardWithRetry 主循环骨架：429 无限重试（分类驱动退避）；网关层 5xx 与网络层错误
// 共用重试预算（-1 = 无限），5xx 耗尽后拦截包装（见 retryGatewayFailure / retryNetworkFailure /
// wrapGatewayFailure）；其余状态码原样返回。
func forwardWithRetry(ctx context.Context, upstreamURL string, bodyBytes []byte,
	originalHeader http.Header, cfg *Config, logger *Logger, reqID string, client *http.Client) (*http.Response, error) {

	attempt := 0
	rampIndex := 0
	// 5xx 状态与网络层错误共用的重试预算，独立于 429 的无限重试：同一请求无论怎样
	// 混合失败，总尝试次数 = 1 + Max5xxRetries（-1 时无上限，直到客户端断开），
	// 退避曲线也连续共用。
	hardRetries := 0

	for {
		attempt++
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, err
		}

		prepareUpstreamHeader(req.Header, originalHeader)
		// 客户端自带 Accept-Encoding 时 Transport 不透明解压，429 分类 / 5xx HTML 检测拿到的会是压缩字节
		// （压缩的配额耗尽 429 → 无限重试；压缩的 524 HTML → 漏到 agent）。删掉后 Transport 自行协商
		// gzip 并透明解压，网关始终读到明文。
		req.Header.Del("Accept-Encoding")
		// Authorization 已在 originalHeader 中，prepareUpstreamHeader 已原样复制透传。

		resp, err := client.Do(req)
		if ctx.Err() != nil {
			if resp != nil {
				resp.Body.Close()
			}
			return nil, ctx.Err()
		}
		if err != nil {
			// 网络层错误（连接重置/拒绝、DNS 失败、HTTP2 流错误、EOF）：与 5xx 共用同一份
			// 重试预算和退避曲线。Do 报错 = 响应头未到，agent 尚未收到任何字节，重放不可见；
			// 唯一代价是上游可能已执行过一次（免费站可接受，OpenAI SDK 对连接错误同样重试）。
			retried, retryErr := retryNetworkFailure(ctx, err, &rampIndex, &hardRetries, cfg, logger, reqID, attempt)
			if retryErr != nil {
				return nil, retryErr // agent 已断：静默收手
			}
			if retried {
				continue
			}
			return nil, err // 预算耗尽：交给 writeUpstreamFailure 回 502
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			bodySnippet, truncated := readBodySnippet(resp, logger, reqID, attempt)

			class := classify(bodySnippet, resp.Header, cfg)
			logger.Info("req=%s attempt=%d status=429 class=%v retry_after=%q upstream=%s",
				reqID, attempt, class, resp.Header.Get("Retry-After"), upstreamURL)

			if class == ClassQuotaExhausted {
				if truncated { // 命中截断上限：透传副本可能不再是合法 JSON
					logger.Warn("req=%s quota_exhausted body truncated at %d bytes", reqID, max429BodyBytes)
				}
				logger.Info("req=%s quota_exhausted final=passthrough", reqID)
				return buildSyntheticResponse(resp, bodySnippet), nil
			}

			ramp := rampFor(class, cfg)
			capped := capRetryAfter(resp.Header.Get("Retry-After"), ramp, cfg.RetryAfterCapRatio)
			rampDelay := computeRampDelay(ramp, rampIndex)
			minDelayMs := slices.Min(ramp.DelaysMs)
			delay := decideDelay(capped, rampDelay, minDelayMs, ramp.JitterRatio, cfg.SmallRetryAfterFixed)
			rampIndex++ // 无论是否使用 Retry-After 都递增

			logger.Info("req=%s attempt=%d sleep_ms=%d small_ra_fixed=%v capped_ms=%d ramp_ms=%d min_ms=%d before_attempt=%d",
				reqID, attempt, delay.Milliseconds(), cfg.SmallRetryAfterFixed,
				capped.Milliseconds(), rampDelay.Milliseconds(), minDelayMs, attempt+1)
			if !sleepWithContext(ctx, delay) {
				return nil, ctx.Err()
			}
			continue
		}

		// 链路层网关错误（502/503/504 + Cloudflare 52x）：按 max5xxRetries 重试（-1 = 无限），
		// 耗尽后拦截 HTML 包装为 OpenAI 兼容 JSON。判定见 isGatewayFailure。
		if isGatewayFailure(resp.StatusCode) {
			bodySnippet, truncated := readBodySnippet(resp, logger, reqID, attempt)

			retried, err := retryGatewayFailure(ctx, resp, &rampIndex, &hardRetries, cfg, logger, reqID, attempt)
			if err != nil {
				return nil, err
			}
			if retried {
				continue
			}
			return wrapGatewayFailure(resp, bodySnippet, truncated, logger, reqID), nil
		}

		logger.Info("req=%s attempt=%d status=%d final=ok", reqID, attempt, resp.StatusCode)
		return resp, nil
	}
}

// hardRetryExhausted 判断 5xx / 网络错误共用的重试预算是否用尽。
// Max5xxRetries < 0（即 -1）表示无限重试：只受客户端 ctx 取消约束。
func hardRetryExhausted(cfg *Config, used int) bool {
	return cfg.Max5xxRetries >= 0 && used >= cfg.Max5xxRetries
}

// retryBudgetLabel 把预算值渲染成日志分母：-1 显示 unlimited。
func retryBudgetLabel(n int) string {
	if n < 0 {
		return "unlimited"
	}
	return strconv.Itoa(n)
}

// retryGatewayFailure 决定网关错误是否继续重试：额度未用尽则按 normalRamp 退避
// （Retry-After 封顶后作下限，rampIndex 与 429 共享保持退避曲线连续），睡眠后返回 true；
// 额度耗尽记 final=5xx_intercept 并返回 false，由调用方走拦截包装。
// 额度与网络层错误共用（见 retryNetworkFailure）；-1 表示无限。
func retryGatewayFailure(ctx context.Context, resp *http.Response, rampIndex, hardRetries *int,
	cfg *Config, logger *Logger, reqID string, attempt int) (bool, error) {
	if hardRetryExhausted(cfg, *hardRetries) {
		logger.Info("req=%s attempt=%d status=%d retry_used=%d/%s final=5xx_intercept",
			reqID, attempt, resp.StatusCode, *hardRetries, retryBudgetLabel(cfg.Max5xxRetries))
		return false, nil
	}

	*hardRetries++
	ramp := &cfg.NormalRamp
	capped := capRetryAfter(resp.Header.Get("Retry-After"), ramp, cfg.RetryAfterCapRatio)
	rampDelay := computeRampDelay(ramp, *rampIndex)
	delay := max(capped, rampDelay) // Retry-After 是下限；max 为 Go 1.21+ 内建
	(*rampIndex)++                  // 与 429 共享，保持退避曲线连续

	logger.Warn("req=%s attempt=%d status=%d final=5xx_retry capped_ms=%d ramp_ms=%d sleep_ms=%d before_attempt=%d",
		reqID, attempt, resp.StatusCode, capped.Milliseconds(), rampDelay.Milliseconds(),
		delay.Milliseconds(), attempt+1)
	if !sleepWithContext(ctx, delay) {
		return false, ctx.Err()
	}
	return true, nil
}

// retryNetworkFailure 决定网络层错误是否继续重试：与 retryGatewayFailure 共用 hardRetries
// 预算与 rampIndex 退避曲线，保证总尝试次数有上限（Max5xxRetries = -1 时无上限，直到
// 客户端断开）。网络错误没有 Retry-After，退避完全由 normalRamp 决定；ctx 已取消
// （agent 断）返回 ctx.Err() 由调用方静默收手。
func retryNetworkFailure(ctx context.Context, cause error, rampIndex, hardRetries *int,
	cfg *Config, logger *Logger, reqID string, attempt int) (bool, error) {
	if hardRetryExhausted(cfg, *hardRetries) {
		logger.Warn("req=%s attempt=%d network_error=%v retry_used=%d/%s final=502",
			reqID, attempt, cause, *hardRetries, retryBudgetLabel(cfg.Max5xxRetries))
		return false, nil
	}

	*hardRetries++
	delay := computeRampDelay(&cfg.NormalRamp, *rampIndex)
	(*rampIndex)++ // 与 429 / 5xx 共享，保持退避曲线连续

	logger.Warn("req=%s attempt=%d network_error=%v retry_used=%d/%s ramp_ms=%d sleep_ms=%d before_attempt=%d",
		reqID, attempt, cause, *hardRetries, retryBudgetLabel(cfg.Max5xxRetries),
		delay.Milliseconds(), delay.Milliseconds(), attempt+1)
	if !sleepWithContext(ctx, delay) {
		return false, ctx.Err()
	}
	return true, nil
}

// wrapGatewayFailure 在 5xx 重试耗尽后生成最终响应：HTML 错误页会令 OpenAI 兼容 SDK
// 解析崩溃，包装为 JSON 并覆写 Content-Type、摘掉 Content-Encoding（新 body 是明文）；
// JSON / 纯文本以 64KB 截断副本透传。
func wrapGatewayFailure(resp *http.Response, bodySnippet []byte, truncated bool, logger *Logger, reqID string) *http.Response {
	lower := strings.ToLower(string(bodySnippet))
	if strings.Contains(lower, "<html") || strings.Contains(lower, "<!doctype html") {
		errorJSON := fmt.Sprintf(`{"error": {"message": "Upstream returned %d with an HTML error page; intercepted and wrapped by llm-retry-gateway.", "type": "upstream_error"}}`, resp.StatusCode)
		resp = buildSyntheticResponse(resp, []byte(errorJSON))
		resp.Header.Set("Content-Type", "application/json; charset=utf-8")
		resp.Header.Del("Content-Encoding") // 新 body 是明文 JSON，原压缩标注必须摘掉
		logger.Info("req=%s final=5xx_wrapped", reqID)
		return resp
	}
	if truncated { // 非 HTML 且命中截断上限：透传副本可能不完整
		logger.Warn("req=%s 5xx body truncated at %d bytes", reqID, max429BodyBytes)
	}
	return buildSyntheticResponse(resp, bodySnippet)
}

func buildSyntheticResponse(orig *http.Response, bodyBytes []byte) *http.Response {
	h := orig.Header.Clone()
	h.Del("Transfer-Encoding")
	h.Set("Content-Length", strconv.Itoa(len(bodyBytes)))
	// 不删 Content-Encoding / Content-Type / Retry-After（端到端头）。
	// 合成响应只出现在「网关已经判定重试无意义」时（配额耗尽 / 5xx 额度用尽），
	// 用 x-should-retry: false 告诉 SDK 别再重发——否则 openai / anthropic SDK 会按 429/5xx
	// 各自再重试 max_retries 次，把网关刚花完的等待时间再乘几倍。
	h.Set("X-Should-Retry", "false")
	return &http.Response{
		Status:        orig.Status,
		StatusCode:    orig.StatusCode,
		Proto:         orig.Proto,
		ProtoMajor:    orig.ProtoMajor,
		ProtoMinor:    orig.ProtoMinor,
		Header:        h,
		Body:          io.NopCloser(bytes.NewReader(bodyBytes)),
		ContentLength: int64(len(bodyBytes)),
		Request:       orig.Request,
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func rampFor(class Classification, cfg *Config) *RampConfig {
	if class == ClassAmbiguousQuota {
		return &cfg.AmbiguousRamp
	}
	return &cfg.NormalRamp
}

// ---------------------------------------------------------------------------
// 8. 分类器
// ---------------------------------------------------------------------------

func extractTextForMatching(bodyBytes []byte) string {
	var v map[string]any
	if err := json.Unmarshal(bodyBytes, &v); err != nil {
		return string(bodyBytes)
	}

	var parts []string
	addString := func(x any) {
		if s, ok := x.(string); ok {
			parts = append(parts, s)
		}
	}
	if e, ok := v["error"].(map[string]any); ok {
		addString(e["type"])
		addString(e["code"])
		addString(e["message"])
	} else {
		addString(v["error"]) // error 为字符串时也能参与匹配
	}
	addString(v["message"])
	addString(v["detail"])
	addString(v["code"])
	return strings.Join(parts, " ")
}

func classify(bodyBytes []byte, headers http.Header, cfg *Config) Classification {
	haystack := strings.ToLower(extractTextForMatching(bodyBytes))

	if matchesAny(haystack, cfg.QuotaExhaustedPatterns) {
		return ClassQuotaExhausted
	}
	if matchesAny(haystack, cfg.RateLimitPatterns) {
		return ClassRateLimit
	}
	if strings.Contains(haystack, "insufficient_quota") {
		return ClassAmbiguousQuota
	}
	if parseRetryAfter(headers.Get("Retry-After")) > 0 {
		return ClassRateLimit
	}
	return ClassUnclassified
}

// matchesAny 大小写不敏感子串匹配任一 pattern（haystack 须已小写化）。
func matchesAny(haystack string, patterns []string) bool {
	for _, p := range patterns {
		if strings.Contains(haystack, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

// readLimited 最多读 limit 字节；多读 1 字节以区分「恰好 limit 长」与「被截断」（truncated）。
func readLimited(body io.Reader, limit int) (buf []byte, truncated bool, err error) {
	buf = make([]byte, 0, min(limit, 1024))
	tmp := make([]byte, 1024)
	for len(buf) <= limit {
		n, readErr := body.Read(tmp[:min(len(tmp), limit+1-len(buf))])
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return buf, len(buf) > limit, readErr
		}
	}
	if len(buf) > limit {
		return buf[:limit], true, nil
	}
	return buf, false, nil
}

// ---------------------------------------------------------------------------
// 9. 退避计算
// ---------------------------------------------------------------------------

// decideDelay 计算重试前的等待时间。
// 当 fixed 为 true 且上游 Retry-After 解析结果 <= 所选 ramp 的 min(delaysMs) 时，
// 延迟固定为 min(delaysMs)×抖动，不再与 rampDelay 取 max（即跳过爬坡序列）；
// 其余情况保持 max(capped, rampDelay)。抽取为纯函数以便单测覆盖两条分支。
func decideDelay(capped, rampDelay time.Duration, minDelayMs int, jitterRatio float64, fixed bool) time.Duration {
	if fixed && capped > 0 && capped <= time.Duration(minDelayMs)*time.Millisecond {
		return jitterDuration(minDelayMs, jitterRatio)
	}
	return max(capped, rampDelay)
}

func computeRampDelay(ramp *RampConfig, index int) time.Duration {
	v := ramp.DelaysMs[index%len(ramp.DelaysMs)]
	return jitterDuration(v, ramp.JitterRatio)
}

// jitterDuration 返回 v×(1±ratio) 的随机时长，保底非负。
// computeRampDelay 与 decideDelay 共用同一抖动公式，保证语义一致。
func jitterDuration(v int, ratio float64) time.Duration {
	jitter := float64(v) * ratio
	actual := float64(v) - jitter + mrand.Float64()*2*jitter
	if actual < 0 {
		actual = 0
	}
	return time.Duration(actual) * time.Millisecond
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if sec, err := strconv.Atoi(v); err == nil && sec >= 0 {
		return time.Duration(sec) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		d := time.Until(t)
		if d < 0 {
			d = 0
		}
		return d
	}
	return 0
}

// capRetryAfter 解析 Retry-After 并封顶为 max(delaysMs) × capRatio；429 与 5xx 重试共用，
// 抽取以免同一段计算在两个分支各写一遍。
// 无有效值返回 0，调用方以 max(capped, rampDelay) 兜底为纯 ramp 延迟。
func capRetryAfter(retryAfter string, ramp *RampConfig, capRatio int) time.Duration {
	ra := parseRetryAfter(retryAfter)
	if ra <= 0 {
		return 0
	}
	capDelay := time.Duration(slices.Max(ramp.DelaysMs)) * time.Millisecond *
		time.Duration(capRatio)
	if capDelay <= 0 { // 极端 capRatio 使整型溢出为负时不封顶，保住 Retry-After 下限语义
		return ra
	}
	return min(ra, capDelay)
}

// ---------------------------------------------------------------------------
// 10. 流式透传 / Header / 错误响应
// ---------------------------------------------------------------------------

func streamResponse(ctx context.Context, w http.ResponseWriter, resp *http.Response, logger *Logger, reqID string) {
	delHopByHop(resp.Header)
	copyHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				// 客户端断开时，Write 通常会立刻报错
				logger.Debug("req=%s stream write error (client gone?): %v", reqID, werr)
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			if err != io.EOF {
				if ctx.Err() != nil {
					// 客户端断开导致请求 context 取消：正常高频现象，降级为 Debug
					logger.Debug("req=%s stream closed by client", reqID)
				} else {
					// context 没取消但 Read 报错，说明是上游服务端异常中断，保留 Warn
					logger.Warn("req=%s stream copy error: %v", reqID, err)
				}
			}
			return
		}
	}
}

func copyHeader(dst, src http.Header) {
	for k, vs := range src {
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// prepareUpstreamHeader 复制客户端请求头并做代理基础清理：剥掉 Host / Content-Length /
// Expect（RFC 7231：代理不得转发 Expect，否则白等 1s ExpectContinueTimeout）与逐跳头，
// 透传与重试两条转发路径共用；重试路径在此之上另行删除 Accept-Encoding（见 forwardWithRetry）。
func prepareUpstreamHeader(dst, src http.Header) {
	copyHeader(dst, src)
	dst.Del("Host")
	dst.Del("Content-Length")
	dst.Del("Expect")
	delHopByHop(dst)
}

// delHopByHop 先展开 Connection / Proxy-Connection 的 token，再删固定 9 项。
// 必须用 Values 而非 Get：Get 只返回第一行，多个 Connection 行会漏删 token。
func delHopByHop(h http.Header) {
	for _, key := range []string{"Connection", "Proxy-Connection"} {
		for _, v := range h.Values(key) {
			for _, token := range strings.Split(v, ",") {
				if t := strings.TrimSpace(token); t != "" {
					h.Del(t)
				}
			}
		}
	}
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// ---------------------------------------------------------------------------
// 11. 工具
// ---------------------------------------------------------------------------

func newRequestID() string {
	b := make([]byte, 4)
	// 失败即系统熵源不可用，属灾难性环境问题；reqID 仅用于日志关联，忽略之。
	_, _ = crand.Read(b)
	return fmt.Sprintf("%x", b)
}
