package cmd

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mnizarzr/wol/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleApiWake(t *testing.T) {
	c := &config.Config{
		Broadcast: config.Broadcast{Address: "255.255.255.255", Port: 9},
	}

	t.Run("invalid mac", func(t *testing.T) {
		called := false
		wake := func(net.HardwareAddr, string) error {
			called = true
			return nil
		}
		req := httptest.NewRequest(http.MethodPost, "/wake", strings.NewReader(`{"mac_address":"not-a-mac"}`))
		rec := httptest.NewRecorder()
		apiRoutes(c, wake).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.False(t, called)
	})

	t.Run("8-byte mac rejected", func(t *testing.T) {
		called := false
		wake := func(net.HardwareAddr, string) error {
			called = true
			return nil
		}
		req := httptest.NewRequest(http.MethodPost, "/wake", strings.NewReader(`{"mac_address":"01:02:03:04:05:06:07:08"}`))
		rec := httptest.NewRecorder()
		apiRoutes(c, wake).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.False(t, called)
	})

	t.Run("missing mac", func(t *testing.T) {
		called := false
		wake := func(net.HardwareAddr, string) error {
			called = true
			return nil
		}
		req := httptest.NewRequest(http.MethodPost, "/wake", strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		apiRoutes(c, wake).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.False(t, called)
	})

	t.Run("valid mac broadcasts", func(t *testing.T) {
		var gotMac net.HardwareAddr
		var gotAddr string
		wake := func(mac net.HardwareAddr, addr string) error {
			gotMac, gotAddr = mac, addr
			return nil
		}
		req := httptest.NewRequest(http.MethodPost, "/wake", strings.NewReader(`{"mac_address":"01:02:03:04:05:06"}`))
		rec := httptest.NewRecorder()
		apiRoutes(c, wake).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Equal(t, mustParseMAC(t, "01:02:03:04:05:06"), gotMac)
		assert.Equal(t, "255.255.255.255:9", gotAddr)
	})

	t.Run("body too large", func(t *testing.T) {
		called := false
		wake := func(net.HardwareAddr, string) error {
			called = true
			return nil
		}
		req := httptest.NewRequest(http.MethodPost, "/wake", strings.NewReader(strings.Repeat("x", maxAPIBody+1)))
		rec := httptest.NewRecorder()
		apiRoutes(c, wake).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.False(t, called)
	})
}

func TestHandleSleepReversesMAC(t *testing.T) {
	const macStr = "01:02:03:04:05:06"
	cfg := &config.Config{
		Broadcast: config.Broadcast{Address: "255.255.255.255", Port: 9},
		Machines:  []config.Machine{{Name: "alpha", Mac: macStr}},
	}

	var gotMac net.HardwareAddr
	wake := func(mac net.HardwareAddr, addr string) error {
		gotMac = mac
		return nil
	}
	req := httptest.NewRequest(http.MethodPost, "/sleep", strings.NewReader("name=alpha"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	newServer(cfg, nil, wake).routes().ServeHTTP(rec, req)

	require.Equal(t, http.StatusSeeOther, rec.Code)
	want := reverseMac(mustParseMAC(t, macStr))
	assert.Equal(t, want, gotMac)
}

func mustParseMAC(t *testing.T, s string) net.HardwareAddr {
	t.Helper()
	mac, err := net.ParseMAC(s)
	require.NoError(t, err)
	return mac
}
