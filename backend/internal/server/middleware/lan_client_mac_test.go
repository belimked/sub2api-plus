//go:build unit || !integration

package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/LuckyKuang/sub2api-plus/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestLANClientMACStripsHeaderAndKeepsValidValue(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name    string
		values  []string
		wantMAC string
	}{
		{name: "absent"},
		{name: "valid", values: []string{"aa:bb:cc:dd:ee:01"}, wantMAC: "aa:bb:cc:dd:ee:01"},
		{name: "uppercase rejected", values: []string{"AA:BB:CC:DD:EE:01"}},
		{name: "malformed", values: []string{"not-a-mac"}},
		{name: "empty", values: []string{""}},
		{name: "repeated", values: []string{"aa:bb:cc:dd:ee:01", "aa:bb:cc:dd:ee:02"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := gin.New()
			router.Use(LANClientMAC())
			var gotMAC string
			var gotHeader []string
			router.POST("/v1/messages", func(c *gin.Context) {
				gotMAC = service.LANClientMACFromContext(c.Request.Context())
				gotHeader = c.Request.Header.Values(service.LANClientMACHeader)
				c.Status(http.StatusNoContent)
			})
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			for _, v := range tt.values {
				req.Header.Add(service.LANClientMACHeader, v)
			}
			router.ServeHTTP(httptest.NewRecorder(), req)
			require.Equal(t, tt.wantMAC, gotMAC)
			require.Empty(t, gotHeader)
		})
	}
}
