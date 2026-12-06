package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mnizarzr/wol/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func strptr(s string) *string { return &s }

// fakePinger is a test Pinger that returns canned reachability per address.
type fakePinger struct {
	reachable map[string]bool
	errors    map[string]error
	calls     *atomic.Int32
}

func (f fakePinger) Reachable(ctx context.Context, host string, port int) (bool, error) {
	if f.calls != nil {
		f.calls.Add(1)
	}
	key := host
	if port > 0 {
		key = net.JoinHostPort(host, strconv.Itoa(port))
	}
	if err, ok := f.errors[key]; ok {
		return false, err
	}
	return f.reachable[key], nil
}

func postActionAPI(cfg *config.Config, wake waker, path, body, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	newServer(cfg, nil, wake).routes().ServeHTTP(rec, req)
	return rec
}

func decodeAction(t *testing.T, rec *httptest.ResponseRecorder) actionResponse {
	t.Helper()
	require.Equal(t, jsonContentType, rec.Header().Get("Content-Type"))
	var resp actionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp
}

func TestHandleIndexRendersMachines(t *testing.T) {
	cfg := &config.Config{
		Machines: []config.Machine{{Name: "alpha", Mac: "01:02:03:04:05:06"}},
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	newServer(cfg, nil, nil).routes().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.Contains(t, body, "alpha")
	// The forms stay in the page, and the script calls the JSON API.
	assert.Contains(t, body, `action="/wake"`)
	assert.Contains(t, body, `action="/sleep"`)
	assert.Contains(t, body, "/api/wake")
	assert.Contains(t, body, "/api/sleep")
	assert.Contains(t, body, `id="action-result"`)
	assert.Contains(t, body, `id="action-result-close"`)
	assert.Contains(t, body, "FLASH_DURATION_MS = 30000")
}

func TestHandleWakeSuccess(t *testing.T) {
	const macStr = "01:02:03:04:05:06"
	cfg := &config.Config{
		// The machine overrides only the broadcast address, so the port should be
		// inherited from the global default.
		Broadcast: config.Broadcast{Address: "255.255.255.255", Port: 9},
		Machines: []config.Machine{{
			Name:      "alpha",
			Mac:       macStr,
			Broadcast: &config.Broadcast{Address: "192.168.1.255"},
		}},
	}

	var (
		gotMac  net.HardwareAddr
		gotAddr string
	)
	wake := func(mac net.HardwareAddr, addr string) error {
		gotMac = mac
		gotAddr = addr
		return nil
	}
	req := httptest.NewRequest(http.MethodPost, "/wake", strings.NewReader("name=alpha"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	newServer(cfg, nil, wake).routes().ServeHTTP(rec, req)

	require.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/", rec.Header().Get("Location"))

	// The configured machine's MAC was parsed and handed to the wake seam.
	want, err := net.ParseMAC(macStr)
	require.NoError(t, err)
	assert.Equal(t, want, gotMac)

	// The per-machine broadcast override was resolved (address overridden, port
	// inherited from the global default) and passed to the wake seam.
	assert.Equal(t, "192.168.1.255:9", gotAddr)

	// A flash message cookie naming the machine is set.
	var flash *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "flash" {
			flash = c
		}
	}
	require.NotNil(t, flash)
	assert.Contains(t, flash.Value, "alpha")
}

// Non-ASCII machine names must survive the flash cookie round-trip (issue #35).
func TestHandleWakeNonASCIIName(t *testing.T) {
	const machineName = "客厅电脑"
	cfg := &config.Config{
		Broadcast: config.Broadcast{Address: "255.255.255.255", Port: 9},
		Machines:  []config.Machine{{Name: machineName, Mac: "01:02:03:04:05:06"}},
	}

	wake := func(mac net.HardwareAddr, addr string) error { return nil }
	body := "name=" + url.QueryEscape(machineName)
	req := httptest.NewRequest(http.MethodPost, "/wake", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	newServer(cfg, nil, wake).routes().ServeHTTP(rec, req)

	require.Equal(t, http.StatusSeeOther, rec.Code)

	var flash *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "flash" {
			flash = c
		}
	}
	require.NotNil(t, flash)

	// Decoded value must preserve the non-ASCII name (no bytes dropped).
	got, err := url.QueryUnescape(flash.Value)
	require.NoError(t, err)
	assert.Contains(t, got, machineName)
}

func TestHandleAPIWake(t *testing.T) {
	const macStr = "01:02:03:04:05:06"
	const jsonType = "application/json; charset=utf-8"

	base := func(name, mac string) *config.Config {
		return &config.Config{
			Broadcast: config.Broadcast{Address: "255.255.255.255", Port: 9},
			Machines:  []config.Machine{{Name: name, Mac: mac}},
		}
	}

	t.Run("valid request", func(t *testing.T) {
		cfg := &config.Config{
			Broadcast: config.Broadcast{Address: "255.255.255.255", Port: 9},
			Machines: []config.Machine{{
				Name:      "alpha",
				Mac:       macStr,
				Broadcast: &config.Broadcast{Address: "192.168.1.255"},
			}},
		}
		var (
			gotMac  net.HardwareAddr
			gotAddr string
		)
		wake := func(mac net.HardwareAddr, addr string) error {
			gotMac = mac
			gotAddr = addr
			return nil
		}
		rec := postActionAPI(cfg, wake, "/api/wake", `{"name":"alpha"}`, jsonType)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, rec.Header().Get("Location"))
		resp := decodeAction(t, rec)
		assert.True(t, resp.OK)
		assert.Contains(t, resp.Message, "Wake-up signal sent to alpha")
		assert.Empty(t, resp.Error)

		want, err := net.ParseMAC(macStr)
		require.NoError(t, err)
		assert.Equal(t, want, gotMac)
		assert.Equal(t, "192.168.1.255:9", gotAddr)
	})

	t.Run("invalid json", func(t *testing.T) {
		called := false
		wake := func(mac net.HardwareAddr, addr string) error {
			called = true
			return nil
		}
		rec := postActionAPI(base("alpha", macStr), wake, "/api/wake", `{`, jsonType)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		resp := decodeAction(t, rec)
		assert.False(t, resp.OK)
		assert.Equal(t, "Invalid JSON", resp.Error)
		assert.False(t, called)
	})

	t.Run("invalid mac", func(t *testing.T) {
		called := false
		wake := func(mac net.HardwareAddr, addr string) error {
			called = true
			return nil
		}
		rec := postActionAPI(base("alpha", "not-a-mac"), wake, "/api/wake", `{"name":"alpha"}`, jsonType)
		require.Equal(t, http.StatusInternalServerError, rec.Code)
		resp := decodeAction(t, rec)
		assert.False(t, resp.OK)
		assert.Contains(t, resp.Error, "MAC")
		assert.False(t, called, "wake must not be called when the configured MAC is invalid")
	})

	t.Run("send failure", func(t *testing.T) {
		wake := func(mac net.HardwareAddr, addr string) error {
			return assert.AnError
		}
		rec := postActionAPI(base("alpha", macStr), wake, "/api/wake", `{"name":"alpha"}`, jsonType)
		require.Equal(t, http.StatusInternalServerError, rec.Code)
		resp := decodeAction(t, rec)
		assert.False(t, resp.OK)
		assert.Contains(t, resp.Error, assert.AnError.Error())
		assert.Empty(t, resp.Message)
	})

	t.Run("unknown machine", func(t *testing.T) {
		called := false
		wake := func(mac net.HardwareAddr, addr string) error {
			called = true
			return nil
		}
		rec := postActionAPI(base("alpha", macStr), wake, "/api/wake", `{"name":"ghost"}`, jsonType)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		resp := decodeAction(t, rec)
		assert.False(t, resp.OK)
		assert.Contains(t, resp.Error, "ghost")
		assert.False(t, called)
	})

	t.Run("missing name", func(t *testing.T) {
		called := false
		wake := func(mac net.HardwareAddr, addr string) error {
			called = true
			return nil
		}
		rec := postActionAPI(base("alpha", macStr), wake, "/api/wake", `{}`, jsonType)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		resp := decodeAction(t, rec)
		assert.False(t, resp.OK)
		assert.Equal(t, "Machine name is required", resp.Error)
		assert.False(t, called)
	})

	t.Run("non json content type", func(t *testing.T) {
		called := false
		wake := func(mac net.HardwareAddr, addr string) error {
			called = true
			return nil
		}
		rec := postActionAPI(base("alpha", macStr), wake, "/api/wake", `{"name":"alpha"}`, "text/plain")
		require.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
		resp := decodeAction(t, rec)
		assert.False(t, resp.OK)
		assert.Contains(t, resp.Error, "application/json")
		assert.False(t, called)
	})

	t.Run("body too large", func(t *testing.T) {
		called := false
		wake := func(mac net.HardwareAddr, addr string) error {
			called = true
			return nil
		}
		rec := postActionAPI(base("alpha", macStr), wake, "/api/wake", strings.Repeat("x", maxAPIBody+1), jsonType)
		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		resp := decodeAction(t, rec)
		assert.False(t, resp.OK)
		assert.False(t, called)
	})

	t.Run("non-ascii name", func(t *testing.T) {
		const machineName = "客厅电脑"
		wake := func(mac net.HardwareAddr, addr string) error { return nil }
		body := `{"name":"` + machineName + `"}`
		rec := postActionAPI(base(machineName, macStr), wake, "/api/wake", body, jsonType)
		require.Equal(t, http.StatusOK, rec.Code)
		resp := decodeAction(t, rec)
		assert.True(t, resp.OK)
		assert.Contains(t, resp.Message, machineName)
	})
}

func TestHandleAPISleepReversesMAC(t *testing.T) {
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
	rec := postActionAPI(cfg, wake, "/api/sleep", `{"name":"alpha"}`, "application/json")

	require.Equal(t, http.StatusOK, rec.Code)
	resp := decodeAction(t, rec)
	assert.True(t, resp.OK)
	assert.Contains(t, resp.Message, "Sleep signal sent to alpha")

	want := reverseMac(mustParseMAC(t, macStr))
	assert.Equal(t, want, gotMac)
}

func TestHandleAPIWakeUsesCanonicalName(t *testing.T) {
	cfg := &config.Config{
		Broadcast: config.Broadcast{Address: "255.255.255.255", Port: 9},
		Machines:  []config.Machine{{Name: "AlphaBox", Mac: "01:02:03:04:05:06"}},
	}
	wake := func(mac net.HardwareAddr, addr string) error { return nil }
	rec := postActionAPI(cfg, wake, "/api/wake", `{"name":"alphabox"}`, "application/json")
	require.Equal(t, http.StatusOK, rec.Code)
	resp := decodeAction(t, rec)
	assert.Contains(t, resp.Message, "AlphaBox")
}

func TestRoutesRejectCrossOriginPosts(t *testing.T) {
	cfg := &config.Config{
		Broadcast: config.Broadcast{Address: "255.255.255.255", Port: 9},
		Machines:  []config.Machine{{Name: "alpha", Mac: "01:02:03:04:05:06"}},
	}
	called := false
	wake := func(mac net.HardwareAddr, addr string) error {
		called = true
		return nil
	}
	handler := newServer(cfg, nil, wake).routes()

	for _, tc := range []struct {
		name      string
		path      string
		body      string
		ctype     string
		secFetch  string
		origin    string
		wantCode  int
		wantWoken bool
	}{
		{
			name:     "cross-site form post blocked",
			path:     "/wake",
			body:     "name=alpha",
			ctype:    "application/x-www-form-urlencoded",
			secFetch: "cross-site",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "cross-origin header blocked",
			path:     "/api/sleep",
			body:     `{"name":"alpha"}`,
			ctype:    "application/json",
			origin:   "https://evil.example",
			wantCode: http.StatusForbidden,
		},
		{
			name:      "same-origin allowed",
			path:      "/api/wake",
			body:      `{"name":"alpha"}`,
			ctype:     "application/json",
			secFetch:  "same-origin",
			wantCode:  http.StatusOK,
			wantWoken: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called = false
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Host = "wol.local:7777"
			req.Header.Set("Content-Type", tc.ctype)
			if tc.secFetch != "" {
				req.Header.Set("Sec-Fetch-Site", tc.secFetch)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assert.Equal(t, tc.wantCode, rec.Code)
			assert.Equal(t, tc.wantWoken, called)
		})
	}
}

func TestFlashCookieRoundTrip(t *testing.T) {
	cfg := &config.Config{
		Broadcast: config.Broadcast{Address: "255.255.255.255", Port: 9},
		Machines:  []config.Machine{{Name: "alpha", Mac: "01:02:03:04:05:06"}},
	}
	wake := func(mac net.HardwareAddr, addr string) error { return nil }
	handler := newServer(cfg, nil, wake).routes()

	postReq := httptest.NewRequest(http.MethodPost, "/sleep", strings.NewReader("name=alpha"))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	require.Equal(t, http.StatusSeeOther, postRec.Code)

	getReq := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range postRec.Result().Cookies() {
		getReq.AddCookie(c)
	}
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, getReq)
	require.Equal(t, http.StatusOK, getRec.Code)

	body := getRec.Body.String()
	assert.Contains(t, body, "Sleep signal sent to alpha")
	assert.Contains(t, body, `class="flash flash--sleep"`)

	var cleared int
	for _, c := range getRec.Result().Cookies() {
		if (c.Name == "flash" || c.Name == "flash_kind") && c.Value == "" {
			cleared++
		}
	}
	assert.Equal(t, 2, cleared)
}

func TestHandleWakeMachineNotFound(t *testing.T) {
	cfg := &config.Config{
		Machines: []config.Machine{{Name: "alpha", Mac: "01:02:03:04:05:06"}},
	}

	called := false
	wake := func(mac net.HardwareAddr, addr string) error {
		called = true
		return nil
	}
	req := httptest.NewRequest(http.MethodPost, "/wake", strings.NewReader("name=ghost"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	newServer(cfg, nil, wake).routes().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.False(t, called, "wake must not be called for an unknown machine")
}

func TestWriteMachinesStatusFrame(t *testing.T) {
	cfg := &config.Config{
		Machines: []config.Machine{
			{Name: "on", IP: strptr("10.0.0.1")},
			{Name: "tcp-on", IP: strptr("10.0.0.4"), Port: 22},
			{Name: "tcp-off", IP: strptr("10.0.0.5"), Port: 3389},
			{Name: "off", IP: strptr("10.0.0.2")},
			{Name: "unknown", IP: nil},
		},
	}
	pinger := fakePinger{reachable: map[string]bool{
		"10.0.0.1":      true,
		"10.0.0.4:22":   true,
		"10.0.0.5:3389": false,
		"10.0.0.2":      false,
	}}
	var buf bytes.Buffer
	require.NoError(t, newServer(cfg, pinger, nil).writeMachinesStatus(context.Background(), &buf))

	out := buf.String()
	require.True(t, strings.HasPrefix(out, "data: "), "frame must start with an SSE data field")
	require.True(t, strings.HasSuffix(out, "\n\n"), "frame must end with a blank line")

	payload := strings.TrimSuffix(strings.TrimPrefix(out, "data: "), "\n\n")
	var statuses map[string]string
	require.NoError(t, json.Unmarshal([]byte(payload), &statuses))
	assert.Equal(t, map[string]string{
		"on":      "online",
		"tcp-on":  "online",
		"tcp-off": "offline",
		"off":     "offline",
		"unknown": "unknown",
	}, statuses)
}

func TestWriteMachinesStatusIncludesPingErrors(t *testing.T) {
	cfg := &config.Config{
		Machines: []config.Machine{
			{Name: "flaky", IP: strptr("10.0.0.3")},
		},
	}
	pinger := fakePinger{errors: map[string]error{
		"10.0.0.3": assert.AnError,
	}}
	var buf bytes.Buffer
	require.NoError(t, newServer(cfg, pinger, nil).writeMachinesStatus(context.Background(), &buf))

	payload := strings.TrimSuffix(strings.TrimPrefix(buf.String(), "data: "), "\n\n")
	var statuses map[string]string
	require.NoError(t, json.Unmarshal([]byte(payload), &statuses))
	assert.Equal(t, map[string]string{"flaky": "unknown"}, statuses)
}

func TestMachinesStatusCachesWithinTTL(t *testing.T) {
	var calls atomic.Int32
	cfg := &config.Config{
		Machines: []config.Machine{{Name: "on", IP: strptr("10.0.0.1")}},
	}
	pinger := fakePinger{
		reachable: map[string]bool{"10.0.0.1": true},
		calls:     &calls,
	}
	srv := newServer(cfg, pinger, nil)

	first := srv.machinesStatus(context.Background())
	second := srv.machinesStatus(context.Background())
	assert.Equal(t, map[string]string{"on": "online"}, first)
	assert.Equal(t, first, second)
	assert.Equal(t, int32(1), calls.Load())
}

type failingWriter struct {
	header http.Header
}

func (f *failingWriter) Header() http.Header       { return f.header }
func (f *failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }
func (f *failingWriter) WriteHeader(int)           {}

func TestHandleStatusStopsOnCancelAndWriteError(t *testing.T) {
	cfg := &config.Config{
		Machines: []config.Machine{{Name: "unknown", IP: nil}},
	}
	srv := newServer(cfg, fakePinger{}, nil)

	t.Run("stops on context cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodGet, "/status", nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		done := make(chan struct{})
		go func() {
			srv.routes().ServeHTTP(rec, req)
			close(done)
		}()

		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("handleStatus did not exit after context cancellation")
		}
		assert.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
		assert.Contains(t, rec.Body.String(), `"unknown":"unknown"`)
	})

	t.Run("stops immediately on write error", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/status", nil)
		fw := &failingWriter{header: make(http.Header)}

		done := make(chan struct{})
		go func() {
			srv.routes().ServeHTTP(fw, req)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("handleStatus did not exit after write failure")
		}
	})
}

func TestProbingPingerTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port

	p := newProbingPinger(false)
	reachable, err := p.Reachable(context.Background(), "127.0.0.1", port)
	require.NoError(t, err)
	assert.True(t, reachable)

	require.NoError(t, ln.Close())
	reachable, err = p.Reachable(context.Background(), "127.0.0.1", port)
	require.NoError(t, err)
	assert.False(t, reachable)
}

func TestProbingPingerInvalidPort(t *testing.T) {
	p := newProbingPinger(false)
	for _, port := range []int{-1, 65536} {
		reachable, err := p.Reachable(context.Background(), "127.0.0.1", port)
		require.Error(t, err)
		assert.False(t, reachable)
	}
}
