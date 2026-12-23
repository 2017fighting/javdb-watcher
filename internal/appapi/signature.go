// Package appapi is the transport layer for JavDB's private App API (X-JD v2).
//
// Signing is a request header (`x-jd-sign`, `x-jd-ts`, `x-jd-nonce`): the HMAC
// key is a device secret issued by the server, so each client registers a
// device before its first request.
package appapi

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	// SignatureVersion is the first line of the signed message. It changes
	// only when the upstream protocol generation changes.
	SignatureVersion = "JD2"

	// AppKeyID is the public app identifier sent as x-jd-key when registering
	// a new device.
	AppKeyID = "zgderkluz0"

	// AppKey signs the device registration request. It is public and only
	// buys a per-device secret, which is the credential that matters.
	AppKey = "e1184d85e8e82e466ecc6d6932462eeae0ef6856f15288222234d107b1f812b6"

	nonceBytes = 16
)

// X-JD v2 request header names.
const (
	headerTimestamp = "x-jd-ts"
	headerNonce     = "x-jd-nonce"
	headerSign      = "x-jd-sign"
	headerDevice    = "x-jd-device"
	headerKey       = "x-jd-key"
)

// Signature is the input signed for one request. Query is the exact
// urlencoded query string on the wire, and Body is the exact request body
// bytes; signing covers bytes, not semantics.
type Signature struct {
	DeviceID string
	Secret   string
	Method   string
	Path     string
	Query    string
	Body     []byte
	TS       int64
	Nonce    string
}

// Signed is the three values that go into request headers.
type Signed struct {
	TS    int64
	Nonce string
	Sign  string
}

// message returns the eight-line signed message, newline-separated with no
// trailing newline.
func (s Signature) message(ts int64, nonce string) string {
	digest := sha256.Sum256(s.Body)
	return strings.Join([]string{
		SignatureVersion,
		s.Method,
		s.Path,
		s.Query,
		hex.EncodeToString(digest[:]),
		strconv.FormatInt(ts, 10),
		nonce,
		s.DeviceID,
	}, "\n")
}

// Sign computes a request signature. The returned TS and Nonce must be sent
// verbatim in x-jd-ts and x-jd-nonce.
func Sign(s Signature) (Signed, error) {
	if s.Secret == "" {
		return Signed{}, errors.New("签名缺少密钥：设备未登记或凭据为空")
	}
	ts := s.TS
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	nonce := s.Nonce
	if nonce == "" {
		generated, err := NewNonce()
		if err != nil {
			return Signed{}, err
		}
		nonce = generated
	}

	mac := hmac.New(sha256.New, []byte(s.Secret))
	_, _ = mac.Write([]byte(s.message(ts, nonce)))
	return Signed{TS: ts, Nonce: nonce, Sign: hex.EncodeToString(mac.Sum(nil))}, nil
}

// NewNonce returns 16 random bytes as 32 lowercase hex characters.
func NewNonce() (string, error) {
	raw := make([]byte, nonceBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}
