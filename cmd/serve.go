package cmd

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mnizarzr/wol/config"
	"github.com/mnizarzr/wol/magicpacket"
	probing "github.com/prometheus-community/pro-bing"
	"github.com/spf13/cobra"
)

//go:embed templates/*
var templates embed.FS

// Parsed once at startup; embed contents are fixed in the binary.
var indexTmpl = template.Must(template.ParseFS(templates, "templates/index.html"))

func init() {
	rootCmd.AddCommand(serveCmd)
}

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Serve a web interface to wake up machines",
	Long:  "Serve a web interface that lists all the configured machines and allows you to wake them up",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		if sources := cfg.Sources(); len(sources) > 0 {
			log.Printf("Loaded config from %s", strings.Join(sources, ", "))
		} else {
			log.Print("No config file found; using built-in defaults")
		}

		// Start cron wake-ups when configured; a misconfigured schedule
		// (unknown machine or invalid cron) aborts serve before it listens.
		if len(cfg.Schedules) > 0 {
			sched, err := newScheduler(cfg, broadcastWake)
			cobra.CheckErr(err)
			sched.start()
			log.Printf("Started %d scheduled wake-up(s)", len(cfg.Schedules))
		}

		handler := newServer(cfg, newProbingPinger(cfg.Ping.Privileged), broadcastWake).routes()

		log.Printf("Listening on %s", cfg.Server.Listen)
		err := newHTTPServer(cfg.Server.Listen, handler).ListenAndServe()
		if err != nil {
			cobra.CheckErr(err)
		}
	},
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// Pinger reports whether a network address is currently reachable.
type Pinger interface {
	Reachable(ctx context.Context, host string, port int) (bool, error)
}

// waker sends a wake-on-LAN magic packet to the given MAC address, broadcasting
// to addr (a "host:port" target).
type waker func(mac net.HardwareAddr, addr string) error

// broadcastWake is the production waker: it broadcasts a real magic packet.
func broadcastWake(mac net.HardwareAddr, addr string) error {
	return magicpacket.NewMagicPacket(mac).Broadcast(addr)
}

const statusCacheTTL = 2 * time.Second

// server holds the dependencies for the web handlers. Injecting them (rather
// than reaching for package globals) lets tests substitute fakes for the pinger
// and wake action, so handlers can be exercised without real ICMP or UDP traffic.
type server struct {
	cfg    *config.Config
	pinger Pinger
	wake   waker

	statusMu    sync.Mutex
	statusCache map[string]string
	statusAt    time.Time
}

func newServer(cfg *config.Config, pinger Pinger, wake waker) *server {
	return &server{cfg: cfg, pinger: pinger, wake: wake}
}

// routes registers all HTTP routes and returns the handler.
func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("POST /wake", s.handleAction("wake"))
	mux.HandleFunc("POST /sleep", s.handleAction("sleep"))
	// JSON endpoints the page calls so a result can be shown without reloading.
	// The form routes above stay for browsers that submit the forms directly.
	mux.HandleFunc("POST /api/wake", s.handleAPIAction("wake"))
	mux.HandleFunc("POST /api/sleep", s.handleAPIAction("sleep"))
	mux.HandleFunc("GET /status", s.handleStatus)
	return http.NewCrossOriginProtection().Handler(mux)
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data := map[string]interface{}{
		"Machines": s.cfg.Machines,
		"Version":  version,
		"Commit":   commit,
		"Date":     date,
	}
	data["FlashMessage"], data["FlashKind"] = consumeFlashMessage(w, r)
	if err := indexTmpl.Execute(w, data); err != nil {
		log.Printf("Error executing template: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
}

// setFlashMessage stores a flash message in a cookie, URL-encoded so non-ASCII
// bytes survive net/http's cookie-value validation rather than being dropped.
// kind ("wake" or "sleep") lets the page style the message per action.
func setFlashMessage(w http.ResponseWriter, kind, message string) {
	http.SetCookie(w, &http.Cookie{
		Name:  "flash",
		Value: url.QueryEscape(message),
		Path:  "/",
	})
	http.SetCookie(w, &http.Cookie{
		Name:  "flash_kind",
		Value: kind,
		Path:  "/",
	})
}

// consumeFlashMessage retrieves, decodes, and clears the flash cookies. The
// returned kind is "sleep" or "wake"; anything else falls back to "wake".
func consumeFlashMessage(w http.ResponseWriter, r *http.Request) (message, kind string) {
	cookie, err := r.Cookie("flash")
	if err != nil {
		return "", ""
	}
	kind = "wake"
	if k, err := r.Cookie("flash_kind"); err == nil && k.Value == "sleep" {
		kind = "sleep"
	}

	// Clear the cookies
	for _, name := range []string{"flash", "flash_kind"} {
		http.SetCookie(w, &http.Cookie{
			Name:    name,
			Value:   "",
			Path:    "/",
			Expires: time.Now().Add(-1 * time.Hour),
		})
	}

	// Fall back to the raw value if decoding fails.
	if message, err := url.QueryUnescape(cookie.Value); err == nil {
		return message, kind
	}
	return cookie.Value, kind
}

// statusError is a handler error that should be reported with a specific HTTP status.
type statusError struct {
	status int
	err    error
}

func (e *statusError) Error() string { return e.err.Error() }

func httpStatus(err error) int {
	var se *statusError
	if errors.As(err, &se) {
		return se.status
	}
	return http.StatusInternalServerError
}

// sendAction resolves machineName, reverses the MAC for sleep, and sends the
// magic packet. Callers map a non-nil error to httpStatus.
func (s *server) sendAction(action, machineName string) (string, error) {
	machine, err := s.cfg.MachineByName(machineName)
	if err != nil {
		return "", &statusError{status: http.StatusBadRequest, err: err}
	}

	mac, err := machine.HardwareAddr()
	if err != nil {
		return "", &statusError{status: http.StatusInternalServerError, err: err}
	}

	if action == "sleep" {
		mac = reverseMac(mac)
	}

	addr := s.cfg.BroadcastFor(machine).Addr()
	log.Printf("Sending magic packet to %s via %s", mac, addr)
	if err := s.wake(mac, addr); err != nil {
		log.Printf("Error sending magic packet: %v", err)
		return "", &statusError{status: http.StatusInternalServerError, err: err}
	}

	msg := fmt.Sprintf("Wake-up signal sent to %s. The machine should wake up shortly.", machine.Name)
	if action == "sleep" {
		msg = fmt.Sprintf("Sleep signal sent to %s. The machine should sleep shortly.", machine.Name)
	}
	return msg, nil
}

// handleAction returns a handler for POST /wake or POST /sleep. The form posts
// a machine name, then redirects back to the index with a flash message.
func (s *server) handleAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		msg, err := s.sendAction(action, r.FormValue("name"))
		if err != nil {
			http.Error(w, err.Error(), httpStatus(err))
			return
		}
		setFlashMessage(w, action, msg)
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

// actionRequest is the JSON body for POST /api/wake and POST /api/sleep.
type actionRequest struct {
	Name string `json:"name"`
}

// actionResponse is the JSON body returned by the action API.
type actionResponse struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
}

const jsonContentType = "application/json; charset=utf-8"

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		log.Printf("error encoding JSON response: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", jsonContentType)
	w.WriteHeader(status)
	if _, err := w.Write(append(data, '\n')); err != nil {
		log.Printf("error writing JSON response: %v", err)
	}
}

// decodeJSONBody reads up to maxAPIBody bytes from r.Body and unmarshals JSON
// into dst. On failure it returns an HTTP status code and plain error message.
func decodeJSONBody(r *http.Request, dst any) (int, string) {
	defer func() { _ = r.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(r.Body, maxAPIBody+1))
	if err != nil {
		return http.StatusBadRequest, "Error reading request body"
	}
	if len(body) > maxAPIBody {
		return http.StatusRequestEntityTooLarge, "Request body too large"
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return http.StatusBadRequest, "Invalid JSON"
	}
	return 0, ""
}

// handleAPIAction serves POST /api/wake and POST /api/sleep. The page calls
// these and renders the JSON result in place. sleep reverses the MAC, matching
// the form route.
func (s *server) handleAPIAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			_ = r.Body.Close()
			writeJSON(w, http.StatusUnsupportedMediaType, actionResponse{
				Error: "Content-Type must be application/json",
			})
			return
		}

		var req actionRequest
		if status, errMsg := decodeJSONBody(r, &req); status != 0 {
			writeJSON(w, status, actionResponse{Error: errMsg})
			return
		}
		if req.Name == "" {
			writeJSON(w, http.StatusBadRequest, actionResponse{Error: "Machine name is required"})
			return
		}

		msg, err := s.sendAction(action, req.Name)
		if err != nil {
			writeJSON(w, httpStatus(err), actionResponse{Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, actionResponse{OK: true, Message: msg})
	}
}

// machineStatus returns the status of a single machine.
func (s *server) machineStatus(ctx context.Context, machine config.Machine) (string, error) {
	if machine.IP == nil {
		return "unknown", nil
	}

	reachable, err := s.pinger.Reachable(ctx, *machine.IP, machine.Port)
	if err != nil {
		// Don't log here; machinesStatus logs the error once per machine.
		return "unknown", err
	}
	if reachable {
		return "online", nil
	}

	return "offline", nil
}

// machinesStatus returns a map of machine names to their statuses concurrently,
// reusing a short-lived cache so multiple SSE clients share probes.
func (s *server) machinesStatus(ctx context.Context) map[string]string {
	s.statusMu.Lock()
	if s.statusCache != nil && time.Since(s.statusAt) < statusCacheTTL {
		cached := maps.Clone(s.statusCache)
		s.statusMu.Unlock()
		return cached
	}
	s.statusMu.Unlock()

	var mu sync.Mutex
	statuses := make(map[string]string)
	var wg sync.WaitGroup

	for _, machine := range s.cfg.Machines {
		wg.Add(1)
		go func(machine config.Machine) {
			defer wg.Done()
			status, err := s.machineStatus(ctx, machine)
			if err != nil && ctx.Err() == nil {
				log.Printf("Error getting status for machine %s: %v", machine.Name, err)
			}

			mu.Lock()
			statuses[machine.Name] = status
			mu.Unlock()
		}(machine)
	}

	wg.Wait()

	if ctx.Err() == nil {
		s.statusMu.Lock()
		s.statusCache = maps.Clone(statuses)
		s.statusAt = time.Now()
		s.statusMu.Unlock()
	}

	return statuses
}

// writeMachinesStatus writes a single SSE frame with the current status of all
// machines to w, flushing if w supports it. Extracted from the streaming loop so
// the frame can be tested without running the loop.
func (s *server) writeMachinesStatus(ctx context.Context, w io.Writer) error {
	statuses := s.machinesStatus(ctx)
	data, err := json.Marshal(statuses)
	if err != nil {
		return fmt.Errorf("error marshaling status: %w", err)
	}

	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return fmt.Errorf("error writing status: %w", err)
	}

	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	return nil
}

func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	send := func() bool {
		if err := s.writeMachinesStatus(r.Context(), w); err != nil {
			log.Print(err)
			return false
		}
		return true
	}

	// Sends initial status
	if !send() {
		return
	}

	// Send status updates every few seconds
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if !send() {
				return
			}
		}
	}
}

// probingPinger is the production Pinger, backed by pro-bing.
type probingPinger struct {
	privileged bool
}

func newProbingPinger(privileged bool) *probingPinger {
	return &probingPinger{privileged: privileged}
}

func (p *probingPinger) Reachable(ctx context.Context, host string, port int) (bool, error) {
	if port < 0 || port > 65535 {
		return false, fmt.Errorf("invalid port %d", port)
	}
	if port > 0 {
		dialer := net.Dialer{Timeout: 2 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return false, nil
		}
		_ = conn.Close()
		return true, nil
	}

	pinger, err := probing.NewPinger(host)
	if err != nil {
		// host couldn't be resolved (e.g. an off machine's hostname). Treat as
		// unreachable instead of erroring, so the status poll doesn't log it each tick.
		return false, nil
	}
	// Set privileged mode based on config
	pinger.SetPrivileged(p.privileged)

	// We only want to ping once and wait 2 seconds for a response
	pinger.Timeout = 2 * time.Second
	pinger.Count = 1

	err = pinger.RunWithContext(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, fmt.Errorf("error pinging: %w", err)
	}

	// If we receive even a single packet, the address is reachable
	return pinger.Statistics().PacketsRecv > 0, nil
}
