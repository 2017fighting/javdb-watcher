package appapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

var fakeDevice = Device{ID: "zgderkluz0.fake", Secret: "fake-device-secret"}

type captured struct {
	method string
	path   string
	query  string
	body   string
	header http.Header
}

func (c captured) queryValue(key string) string {
	v, _ := url.ParseQuery(c.query)
	return v.Get(key)
}

func signedOK(c captured, device Device) bool {
	msg := strings.Join([]string{
		SignatureVersion,
		c.method,
		c.path,
		c.query,
		hex.EncodeToString(sha256Sum([]byte(c.body))),
		c.header.Get(headerTimestamp),
		c.header.Get(headerNonce),
		device.ID,
	}, "\n")
	mac := hmac.New(sha256.New, []byte(device.Secret))
	_, _ = mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil)) == c.header.Get(headerSign)
}

func sha256Sum(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}

type fake struct {
	respond       func(c captured) (int, string)
	presetDevice  *Device
	registrations int
	mu            sync.Mutex
}

const invalidSignature = `{"success":0,"action":"InvalidSignature","message":"無效的簽名","data":null}`

func (f *fake) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c := captured{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(body), header: r.Header.Clone()}

	if f.presetDevice == nil && r.URL.Path == "/api/v2/devices" {
		f.mu.Lock()
		f.registrations++
		f.mu.Unlock()
		if !signedOK(c, Device{ID: AppKeyID, Secret: AppKey}) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(invalidSignature))
			return
		}
		_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"device_id":"` + fakeDevice.ID + `","device_secret":"` + fakeDevice.Secret + `"}}`))
		return
	}

	if f.respond != nil {
		if status, body := f.respond(c); status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
	}
	if !signedOK(c, fakeDevice) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(invalidSignature))
		return
	}
	_, _ = w.Write([]byte(envBody(`{"lists":[]}`)))
}

func (f *fake) registered() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.registrations
}

func clientFor(t *testing.T, respond func(c captured) (int, string)) (*Client, *fake, *httptest.Server) {
	t.Helper()
	f := &fake{respond: respond}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	return &Client{
		Host:     srv.URL,
		Identity: DefaultIdentity(),
		Devices:  NewDeviceManager(),
		sleep:    func(time.Duration) {},
	}, f, srv
}

func handlerClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Client{
		Host:     srv.URL,
		Identity: DefaultIdentity(),
		Devices:  StaticDevice(fakeDevice),
	}, srv
}

func envBody(data string) string {
	return `{"success":1,"action":null,"message":null,"data":` + data + `}`
}

func TestGetCarriesV2SignatureAndPublicParams(t *testing.T) {
	var got captured
	c, _, _ := clientFor(t, func(c captured) (int, string) {
		got = c
		return 200, envBody(`{"lists":[]}`)
	})
	c.Token = "tk"

	if err := c.GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil); err != nil {
		t.Fatalf("GetJSON: %v", err)
	}

	if got.method != http.MethodGet || got.path != "/api/v1/lists/simple" {
		t.Errorf("request = %s %s, want GET /api/v1/lists/simple", got.method, got.path)
	}
	for _, h := range []string{headerTimestamp, headerNonce, headerSign, headerDevice} {
		if got.header.Get(h) == "" {
			t.Errorf("missing %s header", h)
		}
	}
	if got.header.Get(headerKey) != "" {
		t.Error("business request must not carry x-jd-key")
	}
	if got.header.Get("jdsignature") != "" {
		t.Error("legacy jdsignature header must not appear")
	}
	if auth := got.header.Get("authorization"); auth != "Bearer tk" {
		t.Errorf("authorization = %q, want Bearer tk", auth)
	}
	if lang := got.header.Get("accept-language"); lang != "zh-CN" {
		t.Errorf("accept-language = %q, want zh-CN", lang)
	}
	for _, k := range []string{
		"app_channel", "app_version", "app_version_number", "platform",
		"system_version", "device_model", "device_name", "device_uuid",
	} {
		if got.queryValue(k) == "" {
			t.Errorf("public query param %q missing", k)
		}
	}
}

func TestPostPutsPublicParamsInBody(t *testing.T) {
	var got captured
	c, _, _ := clientFor(t, func(c captured) (int, string) {
		got = c
		return 200, envBody(`null`)
	})
	c.Token = "tk"

	form := url.Values{"name": {"remove"}, "movie_id": {"YwrO3B"}}
	if err := c.PostFormJSON(context.Background(), "/api/v1/lists/wanted/movie_actions", form, nil); err != nil {
		t.Fatalf("PostFormJSON: %v", err)
	}
	if got.method != http.MethodPost || got.path != "/api/v1/lists/wanted/movie_actions" {
		t.Errorf("request = %s %s", got.method, got.path)
	}
	if got.query != "" {
		t.Errorf("POST query = %q, want empty", got.query)
	}
	if ct := got.header.Get("content-type"); ct != "application/x-www-form-urlencoded" {
		t.Errorf("content-type = %q, want form encoding", ct)
	}
	parsed, err := url.ParseQuery(got.body)
	if err != nil {
		t.Fatalf("body is not form data: %v (%q)", err, got.body)
	}
	if parsed.Get("name") != "remove" || parsed.Get("movie_id") != "YwrO3B" {
		t.Errorf("body fields = %v", parsed)
	}
	for _, k := range []string{"app_channel", "app_version", "platform", "device_uuid"} {
		if parsed.Get(k) == "" {
			t.Errorf("public param %q missing from body", k)
		}
	}
}

func TestDeviceRegisteredOnceAndReusedAcrossClients(t *testing.T) {
	c, f, srv := clientFor(t, nil)
	c.Token = "tk"

	if err := c.GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil); err != nil {
		t.Fatalf("first GetJSON: %v", err)
	}
	other := &Client{Host: srv.URL, Identity: DefaultIdentity(), Devices: c.Devices, Token: "tk"}
	if err := other.GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil); err != nil {
		t.Fatalf("second GetJSON: %v", err)
	}
	if n := f.registered(); n != 1 {
		t.Errorf("registered %d times, want 1", n)
	}
}

func TestRegistrationRequestShape(t *testing.T) {
	var mu sync.Mutex
	var reg captured
	f := &fake{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/devices" {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			mu.Lock()
			reg = captured{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(body), header: r.Header.Clone()}
			mu.Unlock()
		}
		f.handle(w, r)
	}))
	t.Cleanup(srv.Close)

	c := &Client{Host: srv.URL, Identity: DefaultIdentity(), Token: "should-not-be-sent", sleep: func(time.Duration) {}}
	if err := c.GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil); err != nil {
		t.Fatalf("GetJSON: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if reg.method != http.MethodPost || reg.path != "/api/v2/devices" {
		t.Errorf("registration = %s %s", reg.method, reg.path)
	}
	if reg.header.Get(headerKey) != AppKeyID {
		t.Errorf("x-jd-key = %q, want %q", reg.header.Get(headerKey), AppKeyID)
	}
	if reg.header.Get(headerDevice) != "" {
		t.Error("registration must not carry x-jd-device")
	}
	if reg.header.Get("authorization") != "" {
		t.Error("registration must not carry token")
	}
	if reg.body != "" || reg.query != "" {
		t.Errorf("registration must be empty: body=%q query=%q", reg.body, reg.query)
	}
}

func TestDeviceExpiredReRegistersAndReplaysGetOnly(t *testing.T) {
	var mu sync.Mutex
	expired := false
	c, f, _ := clientFor(t, func(c captured) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if !expired {
			expired = true
			return 200, `{"success":0,"action":"DeviceExpired","message":"設備已過期","data":null}`
		}
		return 200, envBody(`{"lists":[]}`)
	})
	c.Token = "tk"

	if err := c.GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil); err != nil {
		t.Fatalf("GET after DeviceExpired should recover: %v", err)
	}
	if n := f.registered(); n != 2 {
		t.Errorf("registered %d times, want 2", n)
	}

	posts := 0
	f.respond = func(c captured) (int, string) {
		if c.path == "/api/v2/devices" {
			return 0, ""
		}
		posts++
		return 200, `{"success":0,"action":"DeviceExpired","message":"設備已過期","data":null}`
	}
	poison := &Client{Host: c.Host, Identity: DefaultIdentity(), Devices: NewDeviceManager(), Token: "tk", sleep: func(time.Duration) {}}
	if err := poison.PostFormJSON(context.Background(), "/api/v1/lists/x/movie_actions", url.Values{"name": {"remove"}}, nil); err == nil {
		t.Fatal("POST hitting DeviceExpired must return error without replay")
	}
	if posts != 1 {
		t.Errorf("POST sent %d times, want 1", posts)
	}
}

func TestRegistrationFailureSurfacesAsItsOwnError(t *testing.T) {
	c, _, _ := clientFor(t, func(captured) (int, string) {
		return 403, `{"success":0,"action":"Forbidden","message":"app key revoked","data":null}`
	})
	c.Token = "tk"

	err := c.GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil)
	if err == nil {
		t.Fatal("registration rejection must error")
	}
	if !strings.Contains(err.Error(), "Forbidden") {
		t.Errorf("err = %v, want upstream action", err)
	}
	if got := Classify(err); got != CodeProtocol {
		t.Errorf("Classify = %q, want protocol", got)
	}
}

func TestBusinessErrorIsSuccessZeroWithNullAction(t *testing.T) {
	c, _, _ := clientFor(t, func(captured) (int, string) {
		return 200, `{"success":0,"action":null,"message":"名稱 過短","data":null}`
	})
	c.Token = "tk"

	err := c.GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil)
	if err == nil {
		t.Fatal("business error must fail")
	}
	if !IsBusinessError(err) {
		t.Errorf("err = %v, want business error", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Action != "" || !strings.Contains(apiErr.Message, "過短") {
		t.Errorf("APIError = %#v", apiErr)
	}
	if IsPermanent(err) {
		t.Error("business error must not be permanent")
	}
}

func TestAuthErrorOnJWTVerification(t *testing.T) {
	c, _, _ := clientFor(t, func(captured) (int, string) {
		return 200, `{"success":0,"action":"JWTVerificationError","message":"token 无效","data":null}`
	})
	c.Token = "bad"

	err := c.GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil)
	if err == nil {
		t.Fatal("bad token must fail")
	}
	if !IsAuthError(err) {
		t.Errorf("err = %v, want AuthError", err)
	}
	if IsBusinessError(err) {
		t.Error("AuthError must not be business")
	}
	if !IsPermanent(err) {
		t.Error("auth error must be permanent")
	}
}

func TestUpgradeRequiredIsProtocolNotAuth(t *testing.T) {
	hits := 0
	c, _, _ := clientFor(t, func(captured) (int, string) {
		hits++
		return 200, `{"success":0,"action":"UpgradeRequired","message":"請更新 App 到最新版本後再試","data":null}`
	})
	c.Token = "tk"

	err := c.GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil)
	if err == nil {
		t.Fatal("UpgradeRequired must fail")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Action != "UpgradeRequired" {
		t.Fatalf("err = %v, want APIError UpgradeRequired", err)
	}
	if got := Classify(err); got != CodeProtocol {
		t.Errorf("Classify = %q, want protocol", got)
	}
	if !IsPermanent(err) {
		t.Error("UpgradeRequired must be permanent")
	}
	if IsAuthError(err) {
		t.Error("UpgradeRequired is not an auth error")
	}
	if hits != 1 {
		t.Errorf("hits = %d, want 1", hits)
	}
}

func TestSignatureErrorIsNotAuth(t *testing.T) {
	c, _, _ := clientFor(t, func(captured) (int, string) {
		return http.StatusBadRequest, invalidSignature
	})
	c.Token = "tk"

	err := c.GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil)
	if err == nil {
		t.Fatal("InvalidSignature must fail")
	}
	if IsAuthError(err) {
		t.Error("InvalidSignature must not be auth")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Action != "InvalidSignature" {
		t.Fatalf("err = %v, want APIError InvalidSignature", err)
	}
	if apiErr.Status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", apiErr.Status)
	}
	if !IsPermanent(err) || Classify(err) != CodeProtocol {
		t.Errorf("InvalidSignature must be permanent protocol: %v/%v", IsPermanent(err), Classify(err))
	}
}

func TestNonEnvelopeHTTPErrorIsPlainError(t *testing.T) {
	c, _, _ := clientFor(t, func(captured) (int, string) {
		return http.StatusInternalServerError, `{"status":500,"error":"Internal Server Error"}`
	})
	c.Token = "tk"

	err := c.GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil)
	if err == nil {
		t.Fatal("non-envelope 500 must fail")
	}
	if IsAuthError(err) || IsBusinessError(err) {
		t.Errorf("err = %v, must not classify as auth/business", err)
	}
	if IsPermanent(err) {
		t.Error("HTTP 500 must be transient, not permanent")
	}
}

func TestClassifyAndPermanentLockTheMetricHook(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		code      string
		permanent bool
	}{
		{"auth", &AuthError{Action: "JWTVerificationError"}, CodeAuth, true},
		{"signature", &APIError{Action: "InvalidSignature"}, CodeProtocol, true},
		{"protocol generation", &APIError{Action: "UpgradeRequired"}, CodeProtocol, true},
		{"business", &APIError{Message: "same name"}, CodeBusiness, false},
		{"validation", &ValidationError{Message: "short"}, CodeBusiness, false},
		{"bare 5xx", &ProtocolError{Path: "/x", Status: 500}, CodeProtocol, false},
		{"network", &TransportError{Path: "/x", Err: context.DeadlineExceeded}, CodeNetwork, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.err); got != tc.code {
				t.Errorf("Classify = %q, want %q", got, tc.code)
			}
			if got := IsPermanent(tc.err); got != tc.permanent {
				t.Errorf("IsPermanent = %v, want %v", got, tc.permanent)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func okResponse(data string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(envBody(data))),
	}
}

func flakyTransport(failFirst int) (*int, *http.Client) {
	calls := 0
	return &calls, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls <= failFirst {
			return nil, io.ErrUnexpectedEOF
		}
		return okResponse(`{"lists":[]}`), nil
	})}
}

func presetClient(hc *http.Client) *Client {
	return &Client{Host: "http://javdb.test", Identity: DefaultIdentity(), Devices: StaticDevice(fakeDevice), HTTP: hc, sleep: func(time.Duration) {}}
}

func TestClientSharesTransport(t *testing.T) {
	a, b := &Client{}, &Client{}
	if a.httpClient() != b.httpClient() {
		t.Fatal("two zero-value clients got different http.Client")
	}
	if a.httpClient() != a.httpClient() {
		t.Fatal("same client returned different http.Client")
	}
	if a.httpClient().Transport != defaultTransport {
		t.Error("zero-value client did not use defaultTransport")
	}
}

func TestGetRetriesTransportError(t *testing.T) {
	calls, hc := flakyTransport(1)
	if err := presetClient(hc).GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil); err != nil {
		t.Fatalf("GetJSON should succeed after retry: %v", err)
	}
	if *calls != 2 {
		t.Errorf("transport calls = %d, want 2", *calls)
	}
}

func TestGetGivesUpAfterMaxRetries(t *testing.T) {
	calls, hc := flakyTransport(1000)
	err := presetClient(hc).GetJSON(context.Background(), "/api/v1/lists/simple", nil, nil)
	if err == nil {
		t.Fatal("persistent transport failure must error")
	}
	if got := Classify(err); got != CodeNetwork {
		t.Errorf("Classify = %q, want %q", got, CodeNetwork)
	}
	if *calls != 1+maxTransportRetries {
		t.Errorf("transport calls = %d, want %d", *calls, 1+maxTransportRetries)
	}
}

func TestPostFormIsNotRetried(t *testing.T) {
	calls, hc := flakyTransport(1000)
	if err := presetClient(hc).PostFormJSON(context.Background(), "/api/v1/lists/x/movie_actions", url.Values{"name": {"remove"}}, nil); err == nil {
		t.Fatal("POST transport failure must error")
	}
	if *calls != 1 {
		t.Errorf("POST sent %d times, want 1", *calls)
	}
}

func TestCanceledContextIsNotRetried(t *testing.T) {
	calls, hc := flakyTransport(1000)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := presetClient(hc).GetJSON(ctx, "/api/v1/lists/simple", nil, nil); err == nil {
		t.Fatal("canceled ctx must error")
	}
	if *calls != 1 {
		t.Errorf("transport calls = %d, want 1", *calls)
	}
}
