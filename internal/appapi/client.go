// Package appapi 是 JavDB 官方 App 私有 JSON API 的传输层。
//
// 整体移植自 javdb_rss（MIT License）的 internal/appapi（规格 §5.1），
// 于 #51 迁到 X-JD v2 协议。这一层刻意**只放实测确认过的传输事实**，不放任何业务规则：
//
//   - 签名是**请求头**（`x-jd-sign` 等），不是查询参数；密钥是服务端签发给设备的
//     secret，因此每个客户端先登记一台设备（见 device.go）；
//   - 每次请求必须带 8 个公共参数，缺一即 ParameterInvalid。GET 时它们在 query 上，
//     POST 时它们在 **body 里** —— 放错位置会被判 InvalidSignature（判据：#51）；
//   - 响应信封为 {success, action, message, data}。
//
// 错误分类照 #16 的实测分层（规格 §5.1）：
//
//   - 业务校验错 = success:0 + action:null（zh-TW message）——不是凭据/传输问题；
//   - action 非空才是传输/凭据类错（InvalidSignature、JWTVerificationError…）。
//
// 因此判据是先看 success，再看 action，**不看 HTTP 状态码**。
package appapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Identity 是每次请求都要带上的设备与版本信息。
//
// 这 8 个字段全部经实测确认：少任何一个，服务端返回
// `ParameterInvalid: Parameter cannot be empty: <第一个缺的字段>`。
type Identity struct {
	AppChannel       string
	AppVersion       string
	AppVersionNumber string
	Platform         string
	SystemVersion    string
	DeviceModel      string
	DeviceName       string
	DeviceUUID       string
}

// DefaultIdentity 返回一组能通过服务端校验的默认值。
//
// 这些值本身不是秘密，服务端也不校验它们与 token 的同源性 —— 但 device_uuid
// 是签名之外唯一可能被用来做设备指纹的字段，因此固定成一个常量，
// 好让一台实例长期保持同一个身份。
func DefaultIdentity() Identity {
	return Identity{
		AppChannel:       "official",
		AppVersion:       "1.9.44",
		AppVersionNumber: "10944",
		Platform:         "android",
		SystemVersion:    "13",
		DeviceModel:      "Pixel 6",
		DeviceName:       "Pixel",
		DeviceUUID:       "11111111-2222-3333-4444-555555555555",
	}
}

// userAgent 是 App API 使用的 User-Agent（与 javdb-cli 一致）。
const userAgent = "Dart/3.14 (dart:io)"

// DefaultHost is the upstream App API host.
const DefaultHost = "https://jdforrepam.com"

// acceptLanguage is pinned: the screen predicates match Chinese tag names.
const acceptLanguage = "zh-CN"

// values 把 Identity 摊成查询参数。
func (id Identity) values() url.Values {
	return url.Values{
		"app_channel":        {id.AppChannel},
		"app_version":        {id.AppVersion},
		"app_version_number": {id.AppVersionNumber},
		"platform":           {id.Platform},
		"system_version":     {id.SystemVersion},
		"device_model":       {id.DeviceModel},
		"device_name":        {id.DeviceName},
		"device_uuid":        {id.DeviceUUID},
	}
}

// APIError 是服务端在信封里报的业务错误（success:0）。
//
// Action 为空表示「业务校验错」（如名字过短、同名清单）——不是传输或凭据问题。
// Action 非空表示传输/凭据类错，由调用方按 action 再细分。
type APIError struct {
	Action  string
	Message string
	// Status 是 HTTP 状态码。同一个 action 在不同状态下含义不同，
	// 因此保留它供诊断；0 表示响应本来就是 200（信封失败路径）。
	Status int
}

func (e *APIError) Error() string {
	var b strings.Builder
	b.WriteString("javdb api")
	if e.Status != 0 {
		fmt.Fprintf(&b, " (HTTP %d)", e.Status)
	}
	if e.Action != "" {
		fmt.Fprintf(&b, ": %s", e.Action)
	}
	if e.Message != "" {
		fmt.Fprintf(&b, ": %s", e.Message)
	}
	return b.String()
}

// IsBusiness 报告这是不是一次「业务校验错」：success:0 且 action 为空。
//
// 业务错不重试也不当作凭据问题——它是请求内容不合服务端规则（规格 §5.1）。
func (e *APIError) IsBusiness() bool { return e.Action == "" }

// ValidationError 表示请求在本地就被判为不合规（如清单名不在 4–30 字符），
// 根本没发出去。它归 business：要用户改输入，重试无用。
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

// AuthError 表示请求被接受但**凭据有问题** —— 签名对了，token 缺失/过期/被顶下线。
//
// 单独成一型是因为它需要完全不同的处置：普通 APIError 是「这次没拿到数据」，
// AuthError 是「去重新导出 token」。JWTVerificationError 归 auth，并计入
// 规格 §8 的 permanent 结果。
type AuthError struct {
	Action  string
	Message string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("javdb api: 需要重新提供 token (%s): %s", e.Action, e.Message)
}

// TransportError 表示请求根本没走到上游：连接被拒、DNS、TLS、超时。
//
// 它与 ProtocolError 的区别就是处置：网络故障等一会儿重试，协议不一致要查代码。
type TransportError struct {
	Path string
	Err  error
}

func (e *TransportError) Error() string { return fmt.Sprintf("请求 %s: %v", e.Path, e.Err) }
func (e *TransportError) Unwrap() error { return e.Err }

// ProtocolError 表示上游回了响应，但**不是我们认得的标准信封**：
// 裸 HTTP 5xx（如 Cloudflare HTML）、信封解析失败、非 2xx 且无信封。
//
// 这类错意味着「服务端行为与预期不一致」，要查而不是盲重试。
type ProtocolError struct {
	Path    string
	Status  int
	Message string
}

func (e *ProtocolError) Error() string {
	return fmt.Sprintf("请求 %s 响应不符合信封（HTTP %d）: %s", e.Path, e.Status, e.Message)
}

// authActions 是实测与上游一致认定的「凭据有问题」错误名。
var authActions = map[string]bool{
	"JWTVerificationError": true,
	"Unauthorized":         true,
	"LoginRequired":        true,
	"TokenInvalid":         true,
	"TokenExpired":         true,
}

// Client 是一个带签名的 App API 客户端。
type Client struct {
	// Host 形如 https://jdforrepam.com，结尾斜杠会被去掉。
	Host string
	// Token 是用户手工从 App 导出的 JWT。空字符串表示匿名请求；
	// 非空时也只有明确要求登录态的方法（Lists、Detail、Magnets、
	// TagVocabulary、删清单项）才会带上 Authorization 头，匿名读不附带。
	// 实测（2026-12-23）：lists/simple 与 /api/v4/movies/{id} 匿名即
	// JWTVerificationError，而 movies/tags 的清单项与女优取数匿名可读。
	Token string
	// Identity 是设备与版本信息。
	Identity Identity
	// Devices 提供签名用的设备凭据。同一个实例的所有 Client 应共用一份，
	// 让设备身份在实例内保持一致；为零值时退化成「每个 Client 自己登记一台」，
	// 只适合一次性调用与测试。
	Devices *DeviceManager
	// devicesOnce/fallbackDevices 是 Devices 为空时的懒建一份。
	devicesOnce     sync.Once
	fallbackDevices *DeviceManager
	// HTTP 允许注入测试用的 transport。为零值时使用带超时的默认客户端。
	HTTP *http.Client
	// MinInterval 是同一实例两次上游请求之间的最小间隔（规格 §5.1
	// 「风控纪律」：~1s/req）。<=0 不限速，只用于测试。生产由 main 设为
	// DefaultMinInterval。
	MinInterval time.Duration
	// paceMu/nextSlot 记录上一请求占的时段，让并发的两条循环（poll /
	// subscription）合起来也遵守同一个间隔。
	paceMu   sync.Mutex
	nextSlot time.Time
}

// defaultTransport 是所有 Client 共用的一份 Transport。
//
// 为什么必须共用：早先 httpClient() 每次调用都 new 一个 http.Client，等于每个请求
// 配一份空连接池 —— 于是每条 javdb 请求都得重新走一次 TLS 握手。共用连接池让连接
// 可以复用（同一连接不再重复握手），并保留 net/http 对闲置连接被复用时的自动重试。
var defaultTransport = &http.Transport{
	Proxy:               http.ProxyFromEnvironment,
	DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ForceAttemptHTTP2:   true,
	MaxIdleConns:        8,
	MaxIdleConnsPerHost: 8,
	IdleConnTimeout:     90 * time.Second,
	TLSHandshakeTimeout: 10 * time.Second,
}

// defaultHTTPClient 与 defaultTransport 一起构成零值 Client 的默认出口。
var defaultHTTPClient = &http.Client{Timeout: 20 * time.Second, Transport: defaultTransport}

// 传输错重打两次，间隔按 retryBase 指数退避；上限刻意小：javdb 有并发自帽
// （规格 §5.1），重试不能变成放大流量。
const (
	maxTransportRetries = 2
	retryBase           = 400 * time.Millisecond
)

// 默认请求间隔：javdb 有并发自帽与临时封号，javdb_rss 的先例是 ~0.85s/req，
// 这里取整到 1s。一个订阅轮 ~40 个请求也只花 ~40s，远小于 15m 的循环间隔。
const DefaultMinInterval = time.Second

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTPClient
}

// retryable 报告这次失败值不值得重打：只有「幂等、无请求体」的 GET 上的传输错
// （连接被断、DNS、TLS 握手）才重打。
//
// 其余一律不重打：POST /api/v1/lists 建清单不幂等；业务错与协议错是「要改东西」，
// 立刻返回原文比藏着掖着更有用；ctx 已经取消时重打只会白等（那一条由 exchange 判定）。
func retryable(method string, err error) bool {
	if method != http.MethodGet {
		return false
	}
	var te *TransportError
	return errors.As(err, &te)
}

// envelope 是服务端的响应信封。
//
// success 在实测中出现过 0/1 两种数值形态，上游还见过布尔形态，
// 因此用 any 接住再自行判断。
type envelope struct {
	Success any             `json:"success"`
	Action  string          `json:"action"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// successTruthy 判断信封里的 success 是否表示成功。
//
// 实测成功返回 {"success":1,...}、失败返回 {"success":0,...}。
// 同时接受布尔与字符串形态，因为这个字段的类型没有被固定下来。
func successTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0
	case string:
		return t == "1" || strings.EqualFold(t, "true")
	default:
		return true
	}
}

// GetJSON 发一次签名的 GET，并把信封里的 data 解进 dest。
//
// dest 为 nil 时只校验成功与否，不解析负载。
func (c *Client) GetJSON(ctx context.Context, path string, params url.Values, dest any) error {
	return c.getJSON(ctx, path, params, dest, false)
}

// getJSON 是 GetJSON 的带开关版本：authenticated 为真时才附带 token。
func (c *Client) getJSON(ctx context.Context, path string, params url.Values, dest any, authenticated bool) error {
	raw, err := c.do(ctx, http.MethodGet, path, params, nil, authenticated)
	if err != nil {
		return err
	}
	return decodeInto(path, raw, dest)
}

// postFormJSON 发一次签名的表单 POST；authenticated 为真时才附带 token。
func (c *Client) postFormJSON(ctx context.Context, path string, form url.Values, dest any, authenticated bool) error {
	raw, err := c.do(ctx, http.MethodPost, path, nil, form, authenticated)
	if err != nil {
		return err
	}
	return decodeInto(path, raw, dest)
}

// do 是一条逻辑请求的入口：直接转发给 exchange，由后者组装、签名、发送并处置
// 可恢复失败（重试与设备重新登记都在 exchange 里）。
//
// 上游计量不在这里：调用方拿到结果后自己记 jw_upstream_requests_total
// （成功记 ok，失败按 IsPermanent 分 permanent / transient）。
func (c *Client) do(ctx context.Context, method, path string, params, form url.Values, authenticated bool) (json.RawMessage, error) {
	return c.exchange(ctx, method, path, params, form, authenticated)
}

// exchange 把一条逻辑请求发完，并处置两类可恢复的失败：
//
//   - 传输错（一个响应字节都没收到）在幂等 GET 上有界重打，账在 maxTransportRetries；
//   - 服务端判设备失效（DeviceExpired）时丢弃这台设备、重新登记再签一次，账单独算一次，
//     但**只重放幂等 GET** —— 重放写操作等于替用户重做一遍（规格 §5.1）。
//
// 签名里带时间戳与 nonce，所以每次尝试都重新组装请求，而不是重发同一个 *http.Request。
func (c *Client) exchange(ctx context.Context, method, path string, params, form url.Values, authenticated bool) (json.RawMessage, error) {
	retries := 0
	deviceRecovered := false
	for {
		req, device, err := c.newRequest(ctx, method, path, params, form, authenticated)
		if err != nil {
			return nil, err
		}
		raw, err := c.send(req, path)
		if err == nil {
			return raw, nil
		}

		if !deviceRecovered && isDeviceExpired(err) {
			c.deviceManager().Invalidate(device)
			if method == http.MethodGet && ctx.Err() == nil {
				deviceRecovered = true
				continue
			}
			return nil, err
		}

		if retries >= maxTransportRetries || !retryable(method, err) || ctx.Err() != nil {
			return nil, err
		}
		retries++
		c.wait(retries)
	}
}

// newRequest 组装并签名一次请求，返回请求本身与它用的设备（供失效时丢弃）。
func (c *Client) newRequest(ctx context.Context, method, path string, params, form url.Values, authenticated bool) (*http.Request, Device, error) {
	device, err := c.credentials(ctx)
	if err != nil {
		return nil, Device{}, err
	}
	req, err := c.buildRequest(ctx, method, path, params, form, device, false, authenticated)
	return req, device, err
}

// credentials 取一次签名用的设备凭据。
//
// 失败时不再包一层：registerDevice 已经点明是「登记设备」这一步，上游的 action 也
// 在错误链上，Classify 据此区分「登记被拒 = 协议问题」与「连不上 = 网络」。
func (c *Client) credentials(ctx context.Context) (Device, error) {
	return c.deviceManager().Credentials(ctx, c.registerDevice)
}

// buildRequest 按方法分派公共参数、签名并挂上头。
//
// registering 为真时是「登记新设备」：用 x-jd-key 而非 x-jd-device，且不带 token
// （登记者还没有账号上下文，带上只会让服务端多验一次）。authenticated 为真时
// 才挂 Authorization；匿名读即使 c.Token 非空也不带。
func (c *Client) buildRequest(ctx context.Context, method, path string, params, form url.Values, device Device, registering, authenticated bool) (*http.Request, error) {
	fields := c.Identity.values()

	// 公共参数的位置由方法决定，且**签名覆盖的就是发出去的那一份**：
	//
	//   - GET：全部进 query，签名输入里 Query 就是这串；
	//   - POST：全部进 body，签名输入里 Query 恒为空 —— 实测把公共参数放 query 会得到
	//     InvalidSignature（#51）。这一点不改，光换签名算法照样全挂。
	//
	// 例外是登记设备：它是协议手续，不带公共参数、body 为空（与 javdb-cli 实测一致）。
	var query string
	var payload []byte
	if method == http.MethodPost {
		if !registering {
			mergeValues(fields, form)
			payload = []byte(fields.Encode())
		}
	} else {
		mergeValues(fields, params)
		query = fields.Encode()
	}

	u := strings.TrimRight(c.Host, "/") + path
	if query != "" {
		u += "?" + query
	}

	var body io.Reader
	if method == http.MethodPost {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, fmt.Errorf("构造请求: %w", err)
	}

	signed, err := Sign(Signature{
		DeviceID: device.ID,
		Secret:   device.Secret,
		Method:   method,
		Path:     path,
		Query:    query,
		Body:     payload,
	})
	if err != nil {
		return nil, err
	}

	req.Header.Set(headerTimestamp, strconv.FormatInt(signed.TS, 10))
	req.Header.Set(headerNonce, signed.Nonce)
	req.Header.Set(headerSign, signed.Sign)
	if registering {
		req.Header.Set(headerKey, device.ID)
	} else {
		req.Header.Set(headerDevice, device.ID)
		if authenticated && c.Token != "" {
			req.Header.Set("authorization", "Bearer "+c.Token)
		}
	}
	req.Header.Set("user-agent", userAgent)
	req.Header.Set("connection", "keep-alive")
	req.Header.Set("accept-language", acceptLanguage)
	if method == http.MethodPost {
		req.Header.Set("content-type", "application/x-www-form-urlencoded")
	}
	return req, nil
}

// registerDevice 向当前 host 登记一台设备，返回服务端签发的凭据。
//
// 登记本身是 POST /api/v2/devices、**空 body**、用 AppKey 签名（实测与 javdb-cli 一致：
// Content-Length 0，公共参数一个都不带）。它不需要 token，也不需要已有设备。
// 它不计入上游计量：计量数的是「业务请求」，登记是协议的手续。
func (c *Client) registerDevice(ctx context.Context) (Device, error) {
	const path = "/api/v2/devices"

	req, err := c.buildRequest(ctx, http.MethodPost, path, nil, nil,
		Device{ID: AppKeyID, Secret: AppKey}, true, false)
	if err != nil {
		return Device{}, err
	}
	raw, err := c.send(req, path)
	if err != nil {
		return Device{}, fmt.Errorf("登记 JavDB 设备: %w", err)
	}

	var data struct {
		DeviceID     string `json:"device_id"`
		DeviceSecret string `json:"device_secret"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &data); err != nil {
			return Device{}, fmt.Errorf("解析 %s 负载: %w", path, err)
		}
	}
	if data.DeviceID == "" || data.DeviceSecret == "" {
		return Device{}, &ProtocolError{Path: path, Message: "设备登记响应缺 device_id/device_secret"}
	}
	return Device{ID: data.DeviceID, Secret: data.DeviceSecret}, nil
}

// deviceManager 返回签名用的设备来源；零值 Client 也有一份（懒建）。
func (c *Client) deviceManager() *DeviceManager {
	if c.Devices != nil {
		return c.Devices
	}
	c.devicesOnce.Do(func() { c.fallbackDevices = NewDeviceManager() })
	return c.fallbackDevices
}

// mergeValues 把 src 并进 dst（同名以 src 为准）。
func mergeValues(dst, src url.Values) {
	for k, vs := range src {
		for _, v := range vs {
			dst.Set(k, v)
		}
	}
}

// isDeviceExpired 报告这次失败是不是「这台设备被服务端判失效」。
//
// 处置是重新登记，不是换 token：凭据（JWT）与设备是两份独立的东西。
func isDeviceExpired(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Action == "DeviceExpired"
}

// wait 睡一个重试间隔：retryBase、2·retryBase、…
func (c *Client) wait(attempt int) {
	d := retryBase
	for i := 1; i < attempt; i++ {
		d *= 2
	}
	time.Sleep(d)
}

// pace 等到下一个允许发请求的时段。先占槽再等，让并发调用方（两条循环、
// 重试与设备登记）合起来也按 MinInterval 排队。ctx 取消时返回传输类错误，
// 由调用方的通常分类当作 transient 处理。
func (c *Client) pace(ctx context.Context, path string) error {
	if c.MinInterval <= 0 {
		return nil
	}
	c.paceMu.Lock()
	now := time.Now()
	slot := now
	if c.nextSlot.After(now) {
		slot = c.nextSlot
	}
	c.nextSlot = slot.Add(c.MinInterval)
	c.paceMu.Unlock()

	wait := time.Until(slot)
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return &TransportError{Path: path, Err: ctx.Err()}
	case <-timer.C:
		return nil
	}
}

// send 发送一次已签名的请求并解析响应信封。
func (c *Client) send(req *http.Request, path string) (json.RawMessage, error) {
	if err := c.pace(req.Context(), path); err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, &TransportError{Path: path, Err: err}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, &TransportError{Path: path, Err: fmt.Errorf("读取响应: %w", err)}
	}

	// 先尽力解析信封，**不管 HTTP 状态码**。
	//
	// 这一点是实测逼出来的：签名值无效时服务端返回 HTTP 400，但响应体仍然是标准信封。
	//
	//   签名缺失  → HTTP 200 + {"success":0,"action":"ParameterInvalid"}
	//   签名无效  → HTTP 400 + {"success":0,"action":"InvalidSignature"}
	//
	// 如果按状态码提前返回一个字符串错误，action 就丢了 —— 而 action 正是
	// 区分「签名坏了，要改代码」与「网络抖了，等会儿重试」的唯一依据。
	var env envelope
	// 判据是「success 字段存在」而不是「action 非空」——
	// 成功响应里 action 就是 null，用后者会把每条成功响应都误判成解析失败。
	envelopeOK := json.Unmarshal(body, &env) == nil && env.Success != nil

	if envelopeOK && !successTruthy(env.Success) {
		if authActions[env.Action] {
			return nil, &AuthError{Action: env.Action, Message: env.Message}
		}
		return nil, &APIError{Action: env.Action, Message: env.Message, Status: resp.StatusCode}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &ProtocolError{Path: path, Status: resp.StatusCode, Message: truncate(string(body), 200)}
	}
	if !envelopeOK {
		return nil, &ProtocolError{Path: path, Status: resp.StatusCode, Message: "信封解析失败: " + truncate(string(body), 200)}
	}

	if len(env.Data) == 0 || string(env.Data) == "null" {
		return nil, nil
	}
	return env.Data, nil
}

func decodeInto(path string, raw json.RawMessage, dest any) error {
	if dest == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dest); err != nil {
		return fmt.Errorf("解析 %s 负载: %w", path, err)
	}
	return nil
}

// IsAuthError 报告 err 链上是否有凭据类错误。
func IsAuthError(err error) bool {
	var ae *AuthError
	return errors.As(err, &ae)
}

// 稳定的错误分类码，供日志的 error_code 字段使用。
const (
	CodeAuth     = "auth"
	CodeBusiness = "business"
	CodeProtocol = "protocol"
	CodeNetwork  = "network"
)

// Classify 把一次上游错误归成稳定分类码。
//
// 分层照 #16：
//
//	AuthError        → auth（凭据无效/被踢）
//	业务错(action 空) → business（success:0，如清单同名拒/名字过短）
//	ProtocolError    → protocol（非预期响应/信封）
//	其它 APIError     → protocol（含 InvalidSignature：改代码，不是换 token）
//	其余             → network（连接/超时等，等一会儿重试）
func Classify(err error) string {
	var authErr *AuthError
	if errors.As(err, &authErr) {
		return CodeAuth
	}
	var validation *ValidationError
	if errors.As(err, &validation) {
		return CodeBusiness
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.IsBusiness() {
			return CodeBusiness
		}
		return CodeProtocol
	}
	var protoErr *ProtocolError
	if errors.As(err, &protoErr) {
		return CodeProtocol
	}
	return CodeNetwork
}

// IsPermanent 报告一次上游错误是不是**永久**的（重试无用，要人介入/改代码）。
//
// 这是规格 §8 的上游指标钩子：`jw_upstream_requests_total{result="permanent"}`
// 用它判定，所以 5xx/429 必须留在 transient 里：一次 Cloudflare 502 不该伪装成
// 「去换 token」。
//
// permanent = 凭据失效（auth，如 JWTVerificationError）或协议/签名不兼容
// （protocol，如 InvalidSignature）；network 与 5xx/429 是 transient。
func IsPermanent(err error) bool {
	switch Classify(err) {
	case CodeAuth:
		return true
	case CodeProtocol:
		var protoErr *ProtocolError
		if errors.As(err, &protoErr) &&
			(protoErr.Status >= 500 || protoErr.Status == http.StatusTooManyRequests) {
			return false
		}
		return true
	default:
		return false
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
