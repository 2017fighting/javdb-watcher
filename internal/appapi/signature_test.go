package appapi

import (
	"strings"
	"testing"
)

// Golden vectors were computed independently with Python's hashlib/hmac, not
// exported from this implementation.
var goldenVectors = []struct {
	name    string
	input   Signature
	wantMsg string
	want    string
}{
	{
		name: "javdb-cli captured GET /api/v1/lists/simple",
		input: Signature{
			DeviceID: "zgderkluz0.testdevice",
			Secret:   strings.Repeat("a", 64),
			Method:   "GET",
			Path:     "/api/v1/lists/simple",
			Query:    "app_channel=official&app_version=1.9.44&app_version_number=10944&device_model=Pixel+6&device_name=Pixel&device_uuid=11111111-2222-3333-4444-555555555555&limit=5&page=1&platform=android&system_version=13",
			TS:       1797921897,
			Nonce:    "f5b2137a8bb261f37084ee5126f340ca",
		},
		wantMsg: "JD2\nGET\n/api/v1/lists/simple\n" +
			"app_channel=official&app_version=1.9.44&app_version_number=10944&device_model=Pixel+6&device_name=Pixel&device_uuid=11111111-2222-3333-4444-555555555555&limit=5&page=1&platform=android&system_version=13\n" +
			"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855\n" +
			"1797921897\nf5b2137a8bb261f37084ee5126f340ca\nzgderkluz0.testdevice",
		want: "b6f054f5b51ceb3bcea0da40be1665c28eb887e3584787c905f6815d9f9641ad",
	},
	{
		name: "GET empty body digest",
		input: Signature{
			DeviceID: "zgderkluz0.t",
			Secret:   "s3cr3t",
			Method:   "GET",
			Path:     "/api/v1/movies/ZY5eq/magnets",
			Query:    "page=1",
			TS:       1700000000,
			Nonce:    "0123456789abcdef0123456789abcdef",
		},
		wantMsg: "JD2\nGET\n/api/v1/movies/ZY5eq/magnets\npage=1\n" +
			"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855\n" +
			"1700000000\n0123456789abcdef0123456789abcdef\nzgderkluz0.t",
		want: "6c58fa18043091db425f4232574f6ea2854e61f228ccf20693628ccb7d30168c",
	},
	{
		name: "POST query line empty and body bytes signed",
		input: Signature{
			DeviceID: "zgderkluz0.d",
			Secret:   "an0ther-secret",
			Method:   "POST",
			Path:     "/api/v1/lists",
			Query:    "",
			Body:     []byte("description=oh-my-mdc&name=want&app_channel=official"),
			TS:       1770000000,
			Nonce:    "fedcba9876543210fedcba9876543210",
		},
		wantMsg: "JD2\nPOST\n/api/v1/lists\n\n" +
			"ae7687203468ee9a658327f736eb0d0adfede706c63d93824cd4d22df4f6503e\n" +
			"1770000000\nfedcba9876543210fedcba9876543210\nzgderkluz0.d",
		want: "ebe02b947407ad07d01736ade3b4b68e0f8168c4d5e248154b8fdebfcd39e07d",
	},
}

func TestSignGoldenVectors(t *testing.T) {
	for _, g := range goldenVectors {
		t.Run(g.name, func(t *testing.T) {
			s := g.input
			if got := s.message(g.input.TS, g.input.Nonce); got != g.wantMsg {
				t.Errorf("message =\n%q\nwant\n%q", got, g.wantMsg)
			}
			got, err := Sign(s)
			if err != nil {
				t.Fatalf("Sign: %v", err)
			}
			if got.Sign != g.want {
				t.Errorf("Sign = %q, want %q", got.Sign, g.want)
			}
			if got.TS != g.input.TS || got.Nonce != g.input.Nonce {
				t.Errorf("Sign changed ts/nonce: ts=%d nonce=%q", got.TS, got.Nonce)
			}
		})
	}
}

func TestSignRequiresSecret(t *testing.T) {
	if _, err := Sign(Signature{DeviceID: AppKeyID, Method: "GET", Path: "/x"}); err == nil {
		t.Fatal("missing secret must fail locally")
	}
}

func TestSignGeneratesNonceAndTimestamp(t *testing.T) {
	base := Signature{DeviceID: "d", Secret: "s", Method: "GET", Path: "/x"}
	first, err := Sign(base)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	second, err := Sign(base)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if first.TS <= 0 || first.Nonce == "" {
		t.Fatalf("ts/nonce not filled: %+v", first)
	}
	if first.Nonce == second.Nonce {
		t.Error("two signatures reused the same nonce")
	}
	if len(first.Nonce) != 32 || strings.ToLower(first.Nonce) != first.Nonce {
		t.Errorf("nonce = %q, want 32 lowercase hex chars", first.Nonce)
	}
}

func TestDefaultIdentityHasAllRequiredParams(t *testing.T) {
	required := []string{
		"app_channel", "app_version", "app_version_number", "platform",
		"system_version", "device_model", "device_name", "device_uuid",
	}
	v := DefaultIdentity().values()
	for _, k := range required {
		if v.Get(k) == "" {
			t.Errorf("public param %q is empty", k)
		}
	}
	if len(v) != len(required) {
		t.Errorf("public params = %d, want %d", len(v), len(required))
	}
}

func TestAppKeyConstantsArePublicRegistrationKeys(t *testing.T) {
	if SignatureVersion != "JD2" || AppKeyID != "zgderkluz0" {
		t.Errorf("constants changed: version=%q keyID=%q", SignatureVersion, AppKeyID)
	}
	if len(AppKey) != 64 {
		t.Errorf("AppKey length = %d, want 64", len(AppKey))
	}
}
