//go:build unit || !integration

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LuckyKuang/sub2api-plus/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	lanTestSecret = "lan-test-secret-0123456789abcdef0123456789abcdef"
	lanTestMAC    = "aa:bb:cc:dd:ee:01"
)

func newLANTestAccount(enabled any) *Account {
	extra := map[string]any{}
	if enabled != nil {
		extra[lanDeviceIDExtraKey] = enabled
	}
	return &Account{
		ID:          7101,
		Name:        "lan-anthropic-apikey",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{"api_key": "vm-key", "base_url": "https://vm2api.example.com"},
		Extra:       extra,
		Status:      StatusActive,
		Schedulable: true,
	}
}

func newLANTestService() *GatewayService {
	cfg := &config.Config{}
	cfg.Gateway.LANDeviceIDSecret = lanTestSecret
	return &GatewayService{cfg: cfg}
}

func newLANTestContext(path, mac string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, path, nil)
	if mac != "" {
		c.Request = c.Request.WithContext(WithLANClientMAC(c.Request.Context(), mac))
	}
	return c
}

func lanExpectedUserID(t *testing.T, ctx context.Context, account *Account, mac string, body []byte) string {
	t.Helper()
	deviceID := deriveLANDeviceID(lanTestSecret, mac)
	version := ExtractCLIVersion(accountOutboundUserAgent(ctx, account))
	return FormatMetadataUserID(deviceID, "", lanDeviceSessionID(deviceID, body), version)
}

func TestNormalizeLANClientMAC(t *testing.T) {
	valid := []string{"aa:bb:cc:dd:ee:01", " 00:11:22:33:44:55 ", "02:00:00:00:00:00"}
	for _, raw := range valid {
		mac, ok := NormalizeLANClientMAC(raw)
		require.True(t, ok, raw)
		require.Equal(t, strings.TrimSpace(raw), mac)
	}
	invalid := []string{
		"", "AA:BB:CC:DD:EE:01", "aa-bb-cc-dd-ee-01", "aabb.ccdd.ee01", "aa:bb:cc:dd:ee",
		"aa:bb:cc:dd:ee:0g", "aa:bb:cc:dd:ee:01:02", "aa:bb:cc:dd:ee:1", "aa:bb:cc:dd:eee:1",
		"00:00:00:00:00:00", "ff:ff:ff:ff:ff:ff", "aa:bb:cc:dd:ee:01,aa:bb:cc:dd:ee:02",
	}
	for _, raw := range invalid {
		_, ok := NormalizeLANClientMAC(raw)
		require.False(t, ok, raw)
	}
}

func TestDeriveLANDeviceIDStableHMAC(t *testing.T) {
	id := deriveLANDeviceID(lanTestSecret, lanTestMAC)
	require.True(t, isClaudeCodeDeviceID(id))
	require.Equal(t, id, deriveLANDeviceID(lanTestSecret, lanTestMAC))
	require.NotEqual(t, id, deriveLANDeviceID(lanTestSecret, "aa:bb:cc:dd:ee:02"))
	require.NotEqual(t, id, deriveLANDeviceID(lanTestSecret+"x", lanTestMAC))
	// Independent vector: printf 'lan-mac:aa:bb:cc:dd:ee:01' | openssl dgst -sha256 -hmac k
	require.Equal(t, "d242ca7d8ed5b73053685fe7543369435c1a9b8b235c3910f2b331d403140cad", deriveLANDeviceID("k", lanTestMAC))
}

func TestAccountIsLANDeviceIDEnabled(t *testing.T) {
	require.True(t, newLANTestAccount(true).IsLANDeviceIDEnabled())
	require.False(t, newLANTestAccount(nil).IsLANDeviceIDEnabled())
	require.False(t, newLANTestAccount(false).IsLANDeviceIDEnabled())
	require.False(t, newLANTestAccount("true").IsLANDeviceIDEnabled())
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken, AccountTypeBedrock, AccountTypeServiceAccount, AccountTypeUpstream} {
		account := newLANTestAccount(true)
		account.Type = accountType
		require.False(t, account.IsLANDeviceIDEnabled(), accountType)
	}
	openAI := newLANTestAccount(true)
	openAI.Platform = PlatformOpenAI
	require.False(t, openAI.IsLANDeviceIDEnabled())
	var nilAccount *Account
	require.False(t, nilAccount.IsLANDeviceIDEnabled())
}

func TestApplyLANDeviceMetadata(t *testing.T) {
	ctx := WithLANClientMAC(context.Background(), lanTestMAC)
	validLegacy := "user_" + strings.Repeat("a", 64) + "_account__session_" + "123e4567-e89b-42d3-a456-426614174000"
	validJSON := `{"device_id":"client-device","account_uuid":"","session_id":"s-1"}`

	t.Run("valid user_id is never changed", func(t *testing.T) {
		svc := newLANTestService()
		for _, uid := range []string{validLegacy, validJSON} {
			body := []byte(`{"model":"m","metadata":{"user_id":` + jsonString(uid) + `},"messages":[{"role":"user","content":"hi"}]}`)
			out, injected := svc.applyLANDeviceMetadata(ctx, nil, newLANTestAccount(true), body)
			require.False(t, injected)
			require.Equal(t, string(body), string(out))
		}
	})

	t.Run("missing or invalid user_id is filled", func(t *testing.T) {
		svc := newLANTestService()
		account := newLANTestAccount(true)
		bodies := []string{
			`{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"m","metadata":null,"messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"m","metadata":{},"messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"m","metadata":{"user_id":"pi-client"},"messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"m","metadata":{"user_id":""},"messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"m","metadata":{"user_id":42,"tag":"keep"},"messages":[{"role":"user","content":"hi"}]}`,
		}
		for _, raw := range bodies {
			out, injected := svc.applyLANDeviceMetadata(ctx, nil, account, []byte(raw))
			require.True(t, injected, raw)
			uid := gjson.GetBytes(out, "metadata.user_id").String()
			require.Equal(t, lanExpectedUserID(t, ctx, account, lanTestMAC, []byte(raw)), uid, raw)
			parsed := ParseMetadataUserID(uid)
			require.NotNil(t, parsed, raw)
			require.Equal(t, deriveLANDeviceID(lanTestSecret, lanTestMAC), parsed.DeviceID)
			require.Empty(t, parsed.AccountUUID)
			require.Equal(t, gjson.Get(raw, "messages").Raw, gjson.GetBytes(out, "messages").Raw)
		}
		out, _ := svc.applyLANDeviceMetadata(ctx, nil, account, []byte(bodies[5]))
		require.Equal(t, "keep", gjson.GetBytes(out, "metadata.tag").String())
	})

	t.Run("session is stable within a conversation and differs across devices", func(t *testing.T) {
		svc := newLANTestService()
		account := newLANTestAccount(true)
		first := []byte(`{"model":"m","messages":[{"role":"user","content":"plan the work"}]}`)
		later := []byte(`{"model":"m","messages":[{"role":"user","content":"plan the work"},{"role":"assistant","content":"ok"},{"role":"user","content":"next"}]}`)
		a, _ := svc.applyLANDeviceMetadata(ctx, nil, account, first)
		b, _ := svc.applyLANDeviceMetadata(ctx, nil, account, later)
		pa := ParseMetadataUserID(gjson.GetBytes(a, "metadata.user_id").String())
		pb := ParseMetadataUserID(gjson.GetBytes(b, "metadata.user_id").String())
		require.Equal(t, pa.SessionID, pb.SessionID)
		require.Equal(t, pa.DeviceID, pb.DeviceID)

		otherCtx := WithLANClientMAC(context.Background(), "aa:bb:cc:dd:ee:02")
		c, _ := svc.applyLANDeviceMetadata(otherCtx, nil, account, first)
		pc := ParseMetadataUserID(gjson.GetBytes(c, "metadata.user_id").String())
		require.NotEqual(t, pa.DeviceID, pc.DeviceID)
		require.NotEqual(t, pa.SessionID, pc.SessionID)

		// Another LAN-enabled account keeps the device and session (failover).
		otherAccount := newLANTestAccount(true)
		otherAccount.ID++
		d, _ := svc.applyLANDeviceMetadata(ctx, nil, otherAccount, first)
		require.Equal(t, gjson.GetBytes(a, "metadata.user_id").String(), gjson.GetBytes(d, "metadata.user_id").String())
	})

	t.Run("no injection without switch, MAC, secret or object metadata", func(t *testing.T) {
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
		cases := map[string]func() ([]byte, bool){
			"switch off": func() ([]byte, bool) {
				return newLANTestService().applyLANDeviceMetadata(ctx, nil, newLANTestAccount(false), body)
			},
			"switch absent": func() ([]byte, bool) {
				return newLANTestService().applyLANDeviceMetadata(ctx, nil, newLANTestAccount(nil), body)
			},
			"no MAC": func() ([]byte, bool) {
				return newLANTestService().applyLANDeviceMetadata(context.Background(), nil, newLANTestAccount(true), body)
			},
			"oauth account": func() ([]byte, bool) {
				account := newLANTestAccount(true)
				account.Type = AccountTypeOAuth
				return newLANTestService().applyLANDeviceMetadata(ctx, nil, account, body)
			},
			"setup-token account": func() ([]byte, bool) {
				account := newLANTestAccount(true)
				account.Type = AccountTypeSetupToken
				return newLANTestService().applyLANDeviceMetadata(ctx, nil, account, body)
			},
			"no secret": func() ([]byte, bool) {
				return (&GatewayService{cfg: &config.Config{}}).applyLANDeviceMetadata(ctx, nil, newLANTestAccount(true), body)
			},
		}
		for name, run := range cases {
			out, injected := run()
			require.False(t, injected, name)
			require.Equal(t, string(body), string(out), name)
		}

		raw := []byte(`{"model":"m","metadata":"x","messages":[]}`)
		out, injected := newLANTestService().applyLANDeviceMetadata(ctx, nil, newLANTestAccount(true), raw)
		require.False(t, injected)
		require.Equal(t, string(raw), string(out))
	})

	t.Run("MAC from the gin request context", func(t *testing.T) {
		c := newLANTestContext("/v1/messages", lanTestMAC)
		out, injected := newLANTestService().applyLANDeviceMetadata(context.Background(), c, newLANTestAccount(true), []byte(`{"messages":[]}`))
		require.True(t, injected)
		require.NotNil(t, ParseMetadataUserID(gjson.GetBytes(out, "metadata.user_id").String()))
	})
}

func jsonString(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// lanBuilder exercises a Claude forwarding builder and returns the outbound
// request and body.
type lanBuilder func(t *testing.T, svc *GatewayService, c *gin.Context, account *Account, body []byte) (*http.Request, []byte)

func lanBuilders() map[string]lanBuilder {
	return map[string]lanBuilder{
		"messages": func(t *testing.T, svc *GatewayService, c *gin.Context, account *Account, body []byte) (*http.Request, []byte) {
			req, wire, err := svc.buildUpstreamRequest(c.Request.Context(), c, account, body, "vm-key", "apikey", "claude-sonnet-4-5", false, false)
			require.NoError(t, err)
			return req, wire
		},
		"count_tokens": func(t *testing.T, svc *GatewayService, c *gin.Context, account *Account, body []byte) (*http.Request, []byte) {
			req, wire, err := svc.buildCountTokensRequest(c.Request.Context(), c, account, body, "vm-key", "apikey", "claude-sonnet-4-5", false)
			require.NoError(t, err)
			return req, wire
		},
		"messages passthrough": func(t *testing.T, svc *GatewayService, c *gin.Context, account *Account, body []byte) (*http.Request, []byte) {
			req, wire, err := svc.buildUpstreamRequestAnthropicAPIKeyPassthrough(c.Request.Context(), c, account, body, "vm-key")
			require.NoError(t, err)
			return req, wire
		},
		"count_tokens passthrough": func(t *testing.T, svc *GatewayService, c *gin.Context, account *Account, body []byte) (*http.Request, []byte) {
			req, err := svc.buildCountTokensRequestAnthropicAPIKeyPassthrough(c.Request.Context(), c, account, body, "vm-key")
			require.NoError(t, err)
			wire, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			return req, wire
		},
	}
}

func TestLANDeviceMetadataForwardingBuilders(t *testing.T) {
	const sessionHeader = "X-Claude-Code-Session-Id"
	piBody := []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hello from pi"}]}`)
	ccUserID := `{"device_id":"` + strings.Repeat("c", 64) + `","account_uuid":"","session_id":"123e4567-e89b-42d3-a456-426614174000"}`
	ccBody := []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"metadata":{"user_id":` + jsonString(ccUserID) + `},"messages":[{"role":"user","content":"hi"}]}`)

	for name, build := range lanBuilders() {
		t.Run(name+" injects and aligns the session header", func(t *testing.T) {
			account := newLANTestAccount(true)
			c := newLANTestContext("/v1/messages", lanTestMAC)
			c.Request.Header.Set(sessionHeader, "client-session")
			req, wire := build(t, newLANTestService(), c, account, piBody)
			parsed := ParseMetadataUserID(gjson.GetBytes(wire, "metadata.user_id").String())
			require.NotNil(t, parsed)
			require.Equal(t, deriveLANDeviceID(lanTestSecret, lanTestMAC), parsed.DeviceID)
			require.Empty(t, parsed.AccountUUID)
			require.Equal(t, lanDeviceSessionID(parsed.DeviceID, piBody), parsed.SessionID)
			require.Equal(t, parsed.SessionID, req.Header.Get(sessionHeader))
			require.Empty(t, req.Header.Values(LANClientMACHeader))
		})

		t.Run(name+" keeps a valid Claude Code user_id", func(t *testing.T) {
			c := newLANTestContext("/v1/messages", lanTestMAC)
			c.Request.Header.Set(sessionHeader, "123e4567-e89b-42d3-a456-426614174000")
			req, wire := build(t, newLANTestService(), c, newLANTestAccount(true), ccBody)
			require.Equal(t, ccUserID, gjson.GetBytes(wire, "metadata.user_id").String())
			require.Equal(t, "123e4567-e89b-42d3-a456-426614174000", req.Header.Get(sessionHeader))
		})

		t.Run(name+" is unchanged when disabled or without MAC", func(t *testing.T) {
			for _, tc := range []struct {
				account *Account
				mac     string
			}{{newLANTestAccount(false), lanTestMAC}, {newLANTestAccount(true), ""}} {
				c := newLANTestContext("/v1/messages", tc.mac)
				_, wire := build(t, newLANTestService(), c, tc.account, piBody)
				require.False(t, gjson.GetBytes(wire, "metadata").Exists())
			}
		})
	}
}

// The ingress middleware removes X-LAN-Client-MAC; even if a test context still
// carries it, no builder copies it upstream for any account type.
func TestLANClientMACHeaderNeverForwarded(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	for name, build := range lanBuilders() {
		c := newLANTestContext("/v1/messages", lanTestMAC)
		c.Request.Header.Set(LANClientMACHeader, lanTestMAC)
		req, _ := build(t, newLANTestService(), c, newLANTestAccount(true), body)
		require.Empty(t, req.Header.Values(LANClientMACHeader), name)
	}
	oauth := newLANTestAccount(true)
	oauth.Type = AccountTypeOAuth
	oauth.Credentials = map[string]any{"access_token": "oauth-token"}
	c := newLANTestContext("/v1/messages", lanTestMAC)
	c.Request.Header.Set(LANClientMACHeader, lanTestMAC)
	req, wire, err := newLANTestService().buildUpstreamRequest(c.Request.Context(), c, oauth, body, "oauth-token", "oauth", "claude-sonnet-4-5", false, false)
	require.NoError(t, err)
	require.Empty(t, req.Header.Values(LANClientMACHeader))
	require.False(t, gjson.GetBytes(wire, "metadata").Exists(), "OAuth identity rules are unchanged")
}

func TestLANDeviceMetadataCompatAdapters(t *testing.T) {
	tests := []struct {
		name string
		path string
		body []byte
		call func(*GatewayService, context.Context, *gin.Context, *Account, []byte) (*ForwardResult, error)
	}{
		{
			name: "chat completions",
			path: "/v1/chat/completions",
			body: []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]}`),
			call: func(svc *GatewayService, ctx context.Context, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
				return svc.ForwardAsChatCompletions(ctx, c, account, body, nil)
			},
		},
		{
			name: "responses",
			path: "/v1/responses",
			body: []byte(`{"model":"claude-sonnet-4-5","input":"hello"}`),
			call: func(svc *GatewayService, ctx context.Context, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
				return svc.ForwardAsResponses(ctx, c, account, body, nil)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var forwardedMAC []string
			upstream := &queuedHTTPUpstreamStub{
				responses: []*http.Response{{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"X-Request-Id": []string{"lan-429"}},
					Body:       io.NopCloser(http.NoBody),
				}},
				onCall: func(req *http.Request, _ *queuedHTTPUpstreamStub) {
					forwardedMAC = req.Header.Values(LANClientMACHeader)
				},
			}
			svc := newLANTestService()
			svc.httpUpstream = upstream
			svc.tlsFPProfileService = &TLSFingerprintProfileService{}
			c := newLANTestContext(tt.path, lanTestMAC)
			account := newLANTestAccount(true)
			account.Credentials["pool_mode"] = true

			_, _ = tt.call(svc, c.Request.Context(), c, account, tt.body)
			require.Equal(t, 1, upstream.callCount)
			require.Empty(t, forwardedMAC)
			parsed := ParseMetadataUserID(gjson.GetBytes(upstream.requestBodies[0], "metadata.user_id").String())
			require.NotNil(t, parsed)
			require.Equal(t, deriveLANDeviceID(lanTestSecret, lanTestMAC), parsed.DeviceID)
		})
	}
}
