package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// LANClientMACHeader carries the LAN device MAC set by the trusted LAN gateway
// chain. Ingress strips it from every request, so it never reaches an upstream.
const LANClientMACHeader = "X-LAN-Client-MAC"

// lanDeviceIDExtraKey enables LAN device ID injection on an Anthropic API key
// account (accounts.extra.lan_device_id_enabled, default off).
const lanDeviceIDExtraKey = "lan_device_id_enabled"

type lanClientMACContextKey struct{}

// NormalizeLANClientMAC accepts only a lowercase, colon-separated unicast-style
// MAC (xx:xx:xx:xx:xx:xx). The all-zero and broadcast addresses identify no
// device and are rejected.
func NormalizeLANClientMAC(raw string) (string, bool) {
	mac := strings.TrimSpace(raw)
	if len(mac) != 17 {
		return "", false
	}
	for i := 0; i < len(mac); i++ {
		c := mac[i]
		if i%3 == 2 {
			if c != ':' {
				return "", false
			}
			continue
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	if mac == "00:00:00:00:00:00" || mac == "ff:ff:ff:ff:ff:ff" {
		return "", false
	}
	return mac, true
}

// WithLANClientMAC records a validated LAN client MAC on the request context.
func WithLANClientMAC(ctx context.Context, mac string) context.Context {
	if mac == "" {
		return ctx
	}
	return context.WithValue(ctx, lanClientMACContextKey{}, mac)
}

// LANClientMACFromContext returns the validated LAN client MAC, if any.
func LANClientMACFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	mac, _ := ctx.Value(lanClientMACContextKey{}).(string)
	return mac
}

// IsLANDeviceIDEnabled reports whether an Anthropic API key account injects a
// LAN device ID into requests that lack a valid metadata.user_id.
func (a *Account) IsLANDeviceIDEnabled() bool {
	if a == nil || a.Platform != PlatformAnthropic || a.Type != AccountTypeAPIKey || a.Extra == nil {
		return false
	}
	enabled, ok := a.Extra[lanDeviceIDExtraKey].(bool)
	return ok && enabled
}

// deriveLANDeviceID returns hex(HMAC-SHA256(secret, "lan-mac:"+mac)), a
// 64-character lowercase Claude Code device ID.
func deriveLANDeviceID(secret, mac string) string {
	h := hmac.New(sha256.New, []byte(secret))
	_, _ = h.Write([]byte("lan-mac:" + mac))
	return hex.EncodeToString(h.Sum(nil))
}

// lanDeviceSessionID derives a session ID that stays stable while a
// conversation grows: the device ID salts the first user message, as in the
// gateway-generated Claude adapter sessions. It does not depend on the account,
// so failover between LAN-enabled accounts keeps the session.
func lanDeviceSessionID(deviceID string, body []byte) string {
	return generateSessionUUID("lan-session::" + deviceID + "::" + extractFirstUserText(body))
}

// applyLANDeviceMetadata fills metadata.user_id for a LAN-enabled Anthropic API
// key account when the request carries no valid user_id and ingress recorded a
// valid LAN MAC. A valid client user_id is never changed. It returns the body
// and whether a user_id was injected.
func (s *GatewayService) applyLANDeviceMetadata(ctx context.Context, c *gin.Context, account *Account, body []byte) ([]byte, bool) {
	if !account.IsLANDeviceIDEnabled() || len(body) == 0 || s == nil || s.cfg == nil {
		return body, false
	}
	secret := s.cfg.Gateway.LANDeviceIDSecret
	if secret == "" {
		return body, false
	}
	mac := LANClientMACFromContext(ctx)
	if mac == "" && c != nil && c.Request != nil {
		mac = LANClientMACFromContext(c.Request.Context())
	}
	if mac == "" {
		return body, false
	}

	metadata := gjson.GetBytes(body, "metadata")
	if metadata.Exists() && metadata.Type != gjson.Null && !metadata.IsObject() {
		return body, false
	}
	if uid := metadata.Get("user_id"); uid.Type == gjson.String && ParseMetadataUserID(uid.String()) != nil {
		return body, false
	}

	deviceID := deriveLANDeviceID(secret, mac)
	version := ExtractCLIVersion(accountOutboundUserAgent(ctx, account))
	userID := FormatMetadataUserID(deviceID, "", lanDeviceSessionID(deviceID, body), version)

	out := body
	if !metadata.IsObject() {
		next, err := sjson.SetRawBytes(out, "metadata", []byte("{}"))
		if err != nil {
			return body, false
		}
		out = next
	}
	next, err := sjson.SetBytes(out, "metadata.user_id", userID)
	if err != nil {
		return body, false
	}
	return next, true
}

// syncClaudeCodeSessionHeader aligns an outbound X-Claude-Code-Session-Id with
// the session in the final metadata.user_id.
func syncClaudeCodeSessionHeader(header http.Header, body []byte) {
	if getHeaderRaw(header, "X-Claude-Code-Session-Id") == "" {
		return
	}
	if uid := gjson.GetBytes(body, "metadata.user_id").String(); uid != "" {
		if parsed := ParseMetadataUserID(uid); parsed != nil {
			setHeaderRaw(header, "X-Claude-Code-Session-Id", parsed.SessionID)
		}
	}
}
