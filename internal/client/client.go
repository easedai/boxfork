// Package client talks to an boxfork daemon over its HTTP API. The CLI and
// the MCP server are built on it.
package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"boxfork/internal/api"
	"boxfork/internal/gpu"
	"boxfork/internal/sandbox"
	"boxfork/internal/tools"
)

// DefaultURL is where a daemon started with no flags listens.
const DefaultURL = "http://127.0.0.1:7070"

// Client is a connection to one daemon.
type Client struct {
	URL  string
	Key  string
	HTTP *http.Client

	// upgrade is HTTP for the one request that becomes a terminal session.
	// New makes it, so that every session of this client shares one pool of
	// connections as the other calls do. A Client that was not made by New
	// gets one for each session.
	upgrade *http.Client

	// guessed is set when New used DefaultURL because no address was given.
	// A person whose daemon is on another machine meets that address when
	// BOXFORK_URL was never set, and the address alone does not say what to
	// change, so the errors at it name the variable.
	guessed bool

	// answered is set once the daemon answered a request of this client. A
	// daemon that answered and then refuses a connection restarts, or was
	// stopped: see restartWait. A Client that was not made by New has none,
	// and does not wait in a restart.
	answered *atomic.Bool
}

// restartWait bounds how long a request that changes nothing is sent again
// while the daemon restarts, as for an upgrade. The daemon refuses
// connections from the start of its stop until the new daemon listens: a
// few seconds, and some 10 seconds when its stop waits for long requests.
//
// Only a client that the daemon answered before waits, because a refused
// connection says nothing more: a daemon that was never started, or an
// address that is wrong, must not cost a person 10 seconds for each command,
// nor the installer, which asks again each second, 10 times its minute. A
// request that changes something is never sent again: the person sends it
// again once the daemon runs.
var restartWait = 10 * time.Second

// refused reports whether a request failed because nothing listens at the
// address of the daemon. Nothing of the request was sent then.
func refused(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }

// repeatable reports whether a request of the method changes nothing, so
// that it can be sent again.
func repeatable(method string) bool { return method == http.MethodGet || method == http.MethodHead }

// onceKey marks the context of a request that goes once, also in a restart
// of the daemon: its caller has an answer of its own to give in the
// meantime.
type onceKey struct{}

// unreachable says that no daemon answered at the client's address. tried
// is how long the client sent the request again, as it does in a restart of
// the daemon.
func (c *Client) unreachable(err error, tried time.Duration) error {
	switch {
	case refused(err) && tried > 0:
		err = fmt.Errorf("the boxfork daemon at %s could not be reached (%w), also after %s of tries: it was stopped, or its restart takes longer; is \"boxfork serve\" running?",
			c.URL, unwrapURL(err), tried.Round(time.Second))
	case refused(err):
		err = fmt.Errorf("the boxfork daemon at %s could not be reached (%w): it was stopped, or it restarts, as for an upgrade. "+
			"Nothing was sent, so nothing was done: send the request again once the daemon runs; is \"boxfork serve\" running?", c.URL, unwrapURL(err))
	default:
		err = fmt.Errorf("the boxfork daemon at %s could not be reached (%w); is \"boxfork serve\" running?", c.URL, unwrapURL(err))
	}
	if c.guessed {
		err = fmt.Errorf("%w This is the default address, as neither --url nor BOXFORK_URL gives one: for a daemon on another machine, set BOXFORK_URL to its address", err)
	}
	return err
}

// lost says that a request went out and its connection ended before the
// answer came. This client sets no time limit of its own, so the daemon or
// something between the two ended it.
func (c *Client) lost(method string, err error) error {
	err = fmt.Errorf("the connection to the boxfork daemon at %s was lost before the answer came (%w). This client sets no time limit: "+
		"the daemon, or something between the two such as a proxy that ends a connection with no traffic, ended it", c.URL, unwrapURL(err))
	if method != http.MethodGet && method != http.MethodHead {
		err = fmt.Errorf("%w. The daemon can have done the request; it was not sent again", err)
	}
	return err
}

// upgrading is HTTP for a request that upgrades the connection.
func (c *Client) upgrading() *http.Client {
	if c.upgrade != nil {
		return c.upgrade
	}
	return upgradeHTTP(c.HTTP)
}

// upgradeHTTP makes HTTP for a request that upgrades the connection. HTTP/2
// carries no upgrade of a connection: its own code refuses the header
// before the request goes out, and a daemon that serves TLS offers HTTP/2.
// So that one request goes over HTTP/1.1, and every other call of the same
// client keeps whatever it negotiates.
func upgradeHTTP(hc *http.Client) *http.Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	tr, ok := hc.Transport.(*http.Transport)
	if !ok {
		if hc.Transport != nil {
			// A transport of somebody else's: whoever set it decides what
			// it speaks.
			return hc
		}
		tr = http.DefaultTransport.(*http.Transport)
	}
	up := tr.Clone()
	// Both of these turn HTTP/2 off: the documented way is a TLSNextProto
	// that is not nil, and the list of protocols the handshake offers must
	// not name it either.
	up.ForceAttemptHTTP2 = false
	up.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	conf := up.TLSClientConfig
	if conf == nil {
		conf = &tls.Config{}
	} else {
		conf = conf.Clone()
	}
	conf.NextProtos = []string{"http/1.1"}
	up.TLSClientConfig = conf
	// No timeout of its own: a session lasts as long as the person at the
	// terminal does.
	return &http.Client{Transport: up, CheckRedirect: hc.CheckRedirect}
}

// Error is an error the daemon answered with.
type Error struct {
	Status  int
	Code    string
	Message string
	// ExitCode is the status that a shell gives a program that the daemon
	// could not start (the code not_started), and 0 for another error.
	ExitCode int
}

func (e *Error) Error() string { return e.Message }

// ErrorCode is the API's name for the kind of failure, such as "too_large".
func (e *Error) ErrorCode() string { return e.Code }

// NotFound reports whether the daemon said the thing does not exist.
func (e *Error) NotFound() bool { return e.Status == http.StatusNotFound }

// IsNotFound reports whether err says the sandbox or snapshot does not exist.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.NotFound()
}

// DefaultDataDir is where a daemon run by this user keeps its key.
func DefaultDataDir() string {
	if d := os.Getenv("BOXFORK_DATA_DIR"); d != "" {
		return d
	}
	if os.Geteuid() == 0 {
		return "/var/lib/boxfork"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".boxfork"
	}
	return filepath.Join(home, ".boxfork")
}

func isLocal(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := u.Hostname()
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// New makes a client. An empty address falls back to $BOXFORK_URL and then
// to a daemon on this machine; an empty key to $BOXFORK_API_KEY and then,
// for a daemon on this machine, to the key file that daemon wrote.
func New(addr, key string) (*Client, error) {
	if addr == "" {
		addr = os.Getenv("BOXFORK_URL")
	}
	guessed := addr == ""
	if guessed {
		addr = DefaultURL
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	u, err := url.Parse(addr)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("%q is not a daemon address; it should look like %s", addr, DefaultURL)
	}
	addr = strings.TrimRight(addr, "/")
	if key == "" {
		key = os.Getenv("BOXFORK_API_KEY")
	}
	if key == "" && isLocal(addr) {
		path := filepath.Join(DefaultDataDir(), "api-key")
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			key = strings.TrimSpace(string(b))
		case !errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("reading the API key: %w", err)
		}
	}
	if key == "" {
		err := errors.New("no API key: set BOXFORK_API_KEY, or pass --key (the daemon keeps its key in the api-key file of its data directory)")
		if guessed {
			err = fmt.Errorf("%w. The address is the default, %s, as neither --url nor BOXFORK_URL gives one: for a daemon on another machine, set BOXFORK_URL to its address as well", err, DefaultURL)
		}
		return nil, err
	}
	hc := &http.Client{CheckRedirect: noRedirect}
	if pin := os.Getenv(PinEnv); pin != "" {
		conf, err := pinned(pin)
		if err != nil {
			return nil, err
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = conf
		hc.Transport = tr
	}
	return &Client{URL: addr, Key: key, HTTP: hc, upgrade: upgradeHTTP(hc), guessed: guessed, answered: new(atomic.Bool)}, nil
}

// PinEnv names a certificate file. With it set, a daemon reached over HTTPS
// is trusted when it presents exactly that certificate, under whatever name
// it was reached by, and not otherwise. It is how a daemon is asked on its
// own machine, at 127.0.0.1, although its certificate is for its public
// name: the installer does that to see the service really answers over
// HTTPS.
const PinEnv = "BOXFORK_PIN_CERT"

func pinned(file string) (*tls.Config, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("reading the certificate named in %s: %w", PinEnv, err)
	}
	// The first certificate in the file is the server's own; any after it
	// are its chain.
	var want []byte
	for block, rest := pem.Decode(raw); block != nil; block, rest = pem.Decode(rest) {
		if block.Type == "CERTIFICATE" {
			want = block.Bytes
			break
		}
	}
	if want == nil {
		return nil, fmt.Errorf("%s holds no certificate (%s)", file, PinEnv)
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		// The usual check, of the name and the chain, is replaced by a
		// stricter one below: this certificate and no other.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || !bytes.Equal(cs.PeerCertificates[0].Raw, want) {
				return fmt.Errorf("the daemon's certificate is not the one in %s", file)
			}
			// The same certificate is still refused outside its dates,
			// as every client of the daemon refuses it then.
			leaf := cs.PeerCertificates[0]
			if now := time.Now(); now.After(leaf.NotAfter) || now.Before(leaf.NotBefore) {
				return fmt.Errorf("the daemon's certificate, the one in %s, is valid from %s to %s only", file, leaf.NotBefore.UTC().Format(time.RFC3339), leaf.NotAfter.UTC().Format(time.RFC3339))
			}
			return nil
		},
	}, nil
}

// The daemon never redirects. Whatever does is not the daemon, and following
// it would hand the API key to wherever it points.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (c *Client) request(ctx context.Context, method, path string, query url.Values, body io.Reader, contentType string, header ...string) (*http.Response, error) {
	u := c.URL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	// A restart of the daemon is refused connections, and 503
	// daemon_stopping for a request that the stop of the old daemon ended.
	// Only a request that changes nothing goes again, and it has no body.
	again := repeatable(method) && ctx.Value(onceKey{}) == nil && c.answered != nil && c.answered.Load()
	start := time.Now()
	for pause := 100 * time.Millisecond; ; pause = min(2*pause, time.Second) {
		res, wrote, err := c.send(ctx, method, u, body, contentType, header)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// A refused connection first: the transport sends a GET on a
			// new connection when the kept one is gone, as it is after a
			// restart, so the GET went out on the old one and then met the
			// refusal. A request that changes something goes out once.
			if wrote && !refused(err) {
				return nil, c.lost(method, err)
			}
			if !again || !refused(err) {
				return nil, c.unreachable(err, 0)
			}
			if !wait(ctx, start, pause) {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, c.unreachable(err, time.Since(start))
			}
			continue
		}
		if c.answered != nil {
			c.answered.Store(true)
		}
		if again && res.StatusCode == http.StatusServiceUnavailable {
			e := answerErr(res)
			res.Body.Close()
			if e.Code == "daemon_stopping" && wait(ctx, start, pause) {
				continue
			}
			return nil, e
		}
		return c.checked(ctx, res)
	}
}

// wait waits pause before a request goes again in a restart of the daemon.
// It reports false, at once, when the restart took restartWait already, and
// when ctx ends.
func wait(ctx context.Context, start time.Time, pause time.Duration) bool {
	left := restartWait - time.Since(start)
	if left <= 0 {
		return false
	}
	t := time.NewTimer(min(pause, left))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// send sends one request, and reports whether the request went out: that
// tells a daemon that could not be reached from a connection that ended
// while the daemon had the request.
func (c *Client) send(ctx context.Context, method, u string, body io.Reader, contentType string, header []string) (*http.Response, bool, error) {
	var wrote atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(w httptrace.WroteRequestInfo) {
		if w.Err == nil {
			wrote.Store(true)
		}
	}})
	req, err := http.NewRequestWithContext(traced, method, u, body)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := c.HTTP.Do(req)
	return res, wrote.Load(), err
}

// checked gives an answer of the daemon that is not an error, and the
// error of any other answer.
func (c *Client) checked(ctx context.Context, res *http.Response) (*http.Response, error) {
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		res.Body.Close()
		return nil, &Error{Status: res.StatusCode, Code: "http_error", Message: fmt.Sprintf(
			"%s answered with a redirect to %q, which the boxfork daemon never does; it was not followed, so that the API key goes nowhere else. Check the address.",
			c.URL, res.Header.Get("Location"))}
	}
	if res.StatusCode >= 400 {
		defer res.Body.Close()
		e := answerErr(res)
		// A client sends only fields that it knows, so a field that the
		// daemon does not know is one of a later release.
		if m := unknownField.FindStringSubmatch(e.Message); m != nil && e.Status == http.StatusBadRequest && e.Code == "invalid_request" {
			e.Message = c.older(ctx, e.Message, m[1])
		}
		return nil, e
	}
	return res, nil
}

// unknownField finds the field that the daemon refused as one it does not
// know, at the end of its message: "invalid JSON body: unknown field
// "isolation"" for a body, and "Invalid arguments: unknown field
// "isolation"" for a tool call.
var unknownField = regexp.MustCompile(`unknown field "([^"]+)"$`)

// older adds to the refusal of a field that this client has and the daemon
// does not have that a newer daemon has it, with the version of the
// daemon. Only such a refusal costs the question for the version.
func (c *Client) older(ctx context.Context, message, field string) string {
	daemon := "The boxfork daemon"
	if info, err := c.Info(ctx); err == nil && info.Version != "" {
		daemon += " is version " + info.Version + ", which"
	}
	return fmt.Sprintf("%s. %s does not have %q. A newer daemon has it.", message, daemon, field)
}

// answerErr reads the daemon's error body. An answer that is not one of
// those still becomes an Error, so a caller always gets a code.
func answerErr(res *http.Response) *Error {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var e struct {
		Error struct {
			Code     string `json:"code"`
			Message  string `json:"message"`
			ExitCode int    `json:"exit_code"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Error.Message == "" {
		e.Error.Code, e.Error.Message = "http_error", fmt.Sprintf("the daemon answered %s", res.Status)
		if gateway(res.StatusCode) {
			e.Error.Message = fmt.Sprintf("the answer %s did not come from the boxfork daemon, which gives each error with a code: "+
				"something between this client and the daemon, such as a proxy, gave it, for example because it waits a shorter time for an answer than the request took", res.Status)
		}
	}
	return &Error{Status: res.StatusCode, Code: e.Error.Code, Message: e.Error.Message, ExitCode: e.Error.ExitCode}
}

// gateway reports whether a status is the one of a proxy that could not get
// the answer of the server behind it.
func gateway(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

func unwrapURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// call sends in as JSON, if it is not nil, and reads the answer into out, if
// that is not nil.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	contentType := ""
	if in != nil {
		raw, ok := in.(json.RawMessage)
		if !ok {
			var err error
			if raw, err = json.Marshal(in); err != nil {
				return err
			}
		}
		body, contentType = bytes.NewReader(raw), "application/json"
	}
	res, err := c.request(ctx, method, path, query, body, contentType)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		io.Copy(io.Discard, res.Body)
		return nil
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		return fmt.Errorf("the daemon's answer could not be read: %w", err)
	}
	return nil
}

func (c *Client) Info(ctx context.Context) (api.Info, error) {
	var out api.Info
	return out, c.call(ctx, "GET", "/v1/info", nil, nil, &out)
}

func (c *Client) GPUs(ctx context.Context) ([]gpu.Status, error) {
	var out struct {
		GPUs []gpu.Status `json:"gpus"`
	}
	return out.GPUs, c.call(ctx, "GET", "/v1/gpus", nil, nil, &out)
}

// CreateOptions describes a sandbox to start. The zero value starts one from
// the host's default image with its default timeout.
type CreateOptions struct {
	Image    string `json:"image,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
	// Isolation is the level of the sandbox: "trusted", or empty for the
	// daemon's own. Left out, an old daemon takes the request as before.
	Isolation      string            `json:"isolation,omitempty"`
	CPUs           float64           `json:"cpus,omitempty"`
	MemoryMB       int               `json:"memory_mb,omitempty"`
	GPU            int               `json:"gpu,omitempty"`
	TimeoutSeconds *float64          `json:"timeout_seconds,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	Network        *bool             `json:"network,omitempty"`
	// SuspendAfterSeconds is how long the sandbox may sit idle before it is
	// suspended: 0 never; nil, the host's default.
	SuspendAfterSeconds *float64 `json:"suspend_after_seconds,omitempty"`
	// Volumes are volumes to mount, which must exist.
	Volumes []sandbox.Mount `json:"volumes,omitempty"`
	// Placement, through a control service, is the labels of the cluster to
	// start it in, such as {"region": "eu-west-1"}. A daemon ignores it.
	Placement map[string]string `json:"placement,omitempty"`
}

func (c *Client) Create(ctx context.Context, opts CreateOptions) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "POST", "/v1/sandboxes", nil, opts, &out)
}

func (c *Client) List(ctx context.Context) ([]sandbox.Sandbox, error) {
	var out struct {
		Sandboxes []sandbox.Sandbox `json:"sandboxes"`
	}
	return out.Sandboxes, c.call(ctx, "GET", "/v1/sandboxes", nil, nil, &out)
}

func sb(id string) string { return "/v1/sandboxes/" + url.PathEscape(id) }

func (c *Client) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "GET", sb(id), nil, nil, &out)
}

func (c *Client) Kill(ctx context.Context, id string) error {
	return c.call(ctx, "DELETE", sb(id), nil, nil, nil)
}

func (c *Client) Pause(ctx context.Context, id string) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "POST", sb(id)+"/pause", nil, nil, &out)
}

func (c *Client) Resume(ctx context.Context, id string) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "POST", sb(id)+"/resume", nil, nil, &out)
}

// SetTimeout makes the sandbox expire d from now; zero means never.
func (c *Client) SetTimeout(ctx context.Context, id string, d time.Duration) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "POST", sb(id)+"/timeout", nil, map[string]float64{"timeout_seconds": d.Seconds()}, &out)
}

// ExecOptions describes a command. Cmd runs under sh -c; Argv runs as is.
type ExecOptions struct {
	Cmd            string            `json:"cmd,omitempty"`
	Argv           []string          `json:"argv,omitempty"`
	Cwd            string            `json:"cwd,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	TimeoutSeconds float64           `json:"timeout_seconds,omitempty"`
	// Stdin is sent to the command as its input. StdinBytes is the same for
	// input that is not text; give one or the other.
	Stdin      *string `json:"stdin,omitempty"`
	StdinBytes []byte  `json:"stdin_base64,omitempty"`
	Stream     bool    `json:"stream,omitempty"`
}

// Exec runs a command and returns once it has ended.
func (c *Client) Exec(ctx context.Context, id string, opts ExecOptions) (sandbox.Result, error) {
	opts.Stream = false
	var out sandbox.Result
	return out, c.call(ctx, "POST", sb(id)+"/exec", nil, opts, &out)
}

// Event is one step of a streamed command: "started", "stdout", "stderr",
// "exit" or "error".
type Event struct {
	Type     string `json:"type"`
	PID      int    `json:"pid"`
	Data     []byte `json:"data"`
	ExitCode *int   `json:"exit_code"`
	Signal   string `json:"signal"`
	TimedOut bool   `json:"timed_out"`
	Error    string `json:"error"`
	Message  string `json:"message"`
	// Code is the API's error code of an "error" event, where it has one.
	Code string `json:"code"`
}

// ErrCutShort means a streamed command's connection ended before the
// command's exit was reported.
var ErrCutShort = errors.New("the connection ended before the command did; whether it finished is not known")

// ExecStream runs a command, calling on for each event as it happens, and
// returns the exit event.
func (c *Client) ExecStream(ctx context.Context, id string, opts ExecOptions, on func(Event)) (Event, error) {
	opts.Stream = true
	raw, err := json.Marshal(opts)
	if err != nil {
		return Event{}, err
	}
	// This client skips an empty line, so it asks the daemon for one each
	// beat of silence: a proxy on the way then keeps the connection.
	res, err := c.request(ctx, "POST", sb(id)+"/exec", nil, bytes.NewReader(raw), "application/json", api.BeatHeader, "1")
	if err != nil {
		return Event{}, err
	}
	defer res.Body.Close()
	r := bufio.NewReaderSize(res.Body, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var ev Event
			if jerr := json.Unmarshal(line, &ev); jerr != nil {
				return Event{}, fmt.Errorf("the daemon's answer could not be read: %w", jerr)
			}
			switch ev.Type {
			case "exit":
				return ev, nil
			case "error":
				if ev.Code != "" {
					// The status line said 200; the code says what happened.
					return Event{}, &Error{Status: res.StatusCode, Code: ev.Code, Message: ev.Message}
				}
				return Event{}, errors.New(ev.Message)
			}
			if on != nil {
				on(ev)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return Event{}, ctx.Err()
			}
			return Event{}, fmt.Errorf("%w (%v). This client sets no time limit: the daemon, or something between the two such as a proxy "+
				"that ends a connection with no traffic, ended it. The daemon stops a command whose connection ends", ErrCutShort, unwrapURL(err))
		}
	}
}

func (c *Client) Snapshot(ctx context.Context, id string, metadata map[string]string) (sandbox.Snapshot, error) {
	var out sandbox.Snapshot
	return out, c.call(ctx, "POST", sb(id)+"/snapshot", nil, map[string]any{"metadata": metadata}, &out)
}

// ForkOptions describes copies to make. GPU nil gives each copy as many GPUs
// as the original has.
type ForkOptions struct {
	Count          int               `json:"count,omitempty"`
	TimeoutSeconds *float64          `json:"timeout_seconds,omitempty"`
	GPU            *int              `json:"gpu,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	// Isolation is the level of the copies; empty, the original's.
	Isolation string `json:"isolation,omitempty"`
}

func (c *Client) Fork(ctx context.Context, id string, opts ForkOptions) (sandbox.Fork, error) {
	var out sandbox.Fork
	return out, c.call(ctx, "POST", sb(id)+"/fork", nil, opts, &out)
}

// ResetOptions describes a reset: the snapshot whose files the sandbox
// gets, and environment variables for its new container.
type ResetOptions struct {
	Snapshot string            `json:"snapshot"`
	Env      map[string]string `json:"env,omitempty"`
}

// Reset gives a sandbox the files of a snapshot under the same id.
func (c *Client) Reset(ctx context.Context, id string, opts ResetOptions) (sandbox.Sandbox, error) {
	var out sandbox.Sandbox
	return out, c.call(ctx, "POST", sb(id)+"/reset", nil, opts, &out)
}

func (c *Client) ListSnapshots(ctx context.Context) ([]sandbox.Snapshot, error) {
	var out struct {
		Snapshots []sandbox.Snapshot `json:"snapshots"`
	}
	return out.Snapshots, c.call(ctx, "GET", "/v1/snapshots", nil, nil, &out)
}

func (c *Client) GetSnapshot(ctx context.Context, id string) (sandbox.Snapshot, error) {
	var out sandbox.Snapshot
	return out, c.call(ctx, "GET", "/v1/snapshots/"+url.PathEscape(id), nil, nil, &out)
}

func (c *Client) DeleteSnapshot(ctx context.Context, id string) error {
	return c.call(ctx, "DELETE", "/v1/snapshots/"+url.PathEscape(id), nil, nil, nil)
}

// CreateVolume makes an empty volume: storage that outlives the sandboxes
// that mount it.
func (c *Client) CreateVolume(ctx context.Context, name string) (sandbox.Volume, error) {
	var out sandbox.Volume
	return out, c.call(ctx, "POST", "/v1/volumes", nil, map[string]string{"name": name}, &out)
}

func (c *Client) ListVolumes(ctx context.Context) ([]sandbox.Volume, error) {
	var out struct {
		Volumes []sandbox.Volume `json:"volumes"`
	}
	return out.Volumes, c.call(ctx, "GET", "/v1/volumes", nil, nil, &out)
}

// DeleteVolume deletes a volume and what is in it. The daemon refuses while
// a sandbox has it mounted.
func (c *Client) DeleteVolume(ctx context.Context, name string) error {
	return c.call(ctx, "DELETE", "/v1/volumes/"+url.PathEscape(name), nil, nil, nil)
}

// PoolOptions describe a pool of sandboxes kept ready. A pool is known by
// what its sandboxes start from and by their shape.
type PoolOptions struct {
	Image     string  `json:"image,omitempty"`
	Snapshot  string  `json:"snapshot,omitempty"`
	Isolation string  `json:"isolation,omitempty"`
	Size      int     `json:"size"`
	CPUs      float64 `json:"cpus,omitempty"`
	MemoryMB  int     `json:"memory_mb,omitempty"`
	Network   *bool   `json:"network,omitempty"`
	// Placement is as for CreateOptions.
	Placement map[string]string `json:"placement,omitempty"`
}

// SetPool makes a pool, or changes the size of the one that exists for the
// same start and shape. The daemon starts the sandboxes in the background.
func (c *Client) SetPool(ctx context.Context, o PoolOptions) (sandbox.Pool, error) {
	var out sandbox.Pool
	return out, c.call(ctx, "POST", "/v1/pools", nil, o, &out)
}

func (c *Client) ListPools(ctx context.Context) ([]sandbox.Pool, error) {
	var out struct {
		Pools []sandbox.Pool `json:"pools"`
	}
	return out.Pools, c.call(ctx, "GET", "/v1/pools", nil, nil, &out)
}

func (c *Client) GetPool(ctx context.Context, id string) (sandbox.Pool, error) {
	var out sandbox.Pool
	return out, c.call(ctx, "GET", "/v1/pools/"+url.PathEscape(id), nil, nil, &out)
}

// DeletePool deletes a pool and the sandboxes waiting in it. Sandboxes that
// were handed out from it stay.
func (c *Client) DeletePool(ctx context.Context, id string) error {
	return c.call(ctx, "DELETE", "/v1/pools/"+url.PathEscape(id), nil, nil, nil)
}

// File is a file of a sandbox, being downloaded.
type File struct {
	io.ReadCloser
	// Size is how many bytes the file has. A read that ends sooner means
	// the download was cut short.
	Size int64
	// Mode is the file's permission bits, or zero if the daemon did not say.
	Mode uint32
}

// ReadFile opens a file of a sandbox. The caller closes it.
func (c *Client) ReadFile(ctx context.Context, id, path string) (*File, error) {
	return c.ReadFileWithin(ctx, id, path, "")
}

// ReadFileWithin is ReadFile for a file below the directory within of the
// sandbox. The helper then follows no link at within or below it, so a name
// that became a link brings nothing from outside within. A daemon or a
// helper of an earlier build follows each link, as ReadFile does.
func (c *Client) ReadFileWithin(ctx context.Context, id, path, within string) (*File, error) {
	q := url.Values{"path": {path}}
	if within != "" {
		q.Set("within", within)
	}
	res, err := c.request(ctx, "GET", sb(id)+"/files", q, nil, "")
	if err != nil {
		return nil, err
	}
	f := &File{ReadCloser: res.Body, Size: res.ContentLength}
	if mode, err := strconv.ParseUint(res.Header.Get(api.ModeHeader), 8, 32); err == nil {
		f.Mode = uint32(mode) & 0o777
	}
	return f, nil
}

// WriteFile creates or replaces a file. mode is permission bits such as
// 0o644; zero leaves the choice to the daemon.
func (c *Client) WriteFile(ctx context.Context, id, path string, mode uint32, body io.Reader) (int64, error) {
	q := url.Values{"path": {path}}
	if mode != 0 {
		q.Set("mode", fmt.Sprintf("%o", mode))
	}
	res, err := c.request(ctx, "PUT", sb(id)+"/files", q, body, "application/octet-stream")
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	var out struct {
		Size int64 `json:"size"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("the daemon's answer could not be read: %w", err)
	}
	return out.Size, nil
}

// Entry is a file or directory in a sandbox.
type Entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Type    string    `json:"type"`
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	ModTime time.Time `json:"mtime"`
}

func (c *Client) ListDir(ctx context.Context, id, path string) ([]Entry, error) {
	return c.ListDirWithin(ctx, id, path, "")
}

// ListDirWithin is ListDir for a directory at or below the directory within
// of the sandbox, with the rule of ReadFileWithin.
func (c *Client) ListDirWithin(ctx context.Context, id, path, within string) ([]Entry, error) {
	var out struct {
		Entries []Entry `json:"entries"`
	}
	q := url.Values{"path": {path}}
	if within != "" {
		q.Set("within", within)
	}
	return out.Entries, c.call(ctx, "GET", sb(id)+"/files/list", q, nil, &out)
}

// Stat is one entry of a sandbox, by its path. A link is not followed: the
// answer is of the link itself.
func (c *Client) Stat(ctx context.Context, id, path string) (Entry, error) {
	var out Entry
	return out, c.call(ctx, "GET", sb(id)+"/files/stat", url.Values{"path": {path}}, nil, &out)
}

// Mkdir makes a directory of a sandbox, with the directories above it.
func (c *Client) Mkdir(ctx context.Context, id, path string) error {
	return c.call(ctx, "POST", sb(id)+"/files/mkdir", nil, map[string]string{"path": path}, nil)
}

func (c *Client) Remove(ctx context.Context, id, path string) error {
	return c.call(ctx, "DELETE", sb(id)+"/files", url.Values{"path": {path}}, nil, nil)
}

// Tools lists the tools as the daemon defines them. It asks once, also in a
// restart of the daemon: the MCP server asks for the list that an agent
// waits for before it does anything, and has the list of this build to
// give in the meantime.
func (c *Client) Tools(ctx context.Context) ([]tools.Tool, error) {
	var out struct {
		Tools []tools.Tool `json:"tools"`
	}
	return out.Tools, c.call(context.WithValue(ctx, onceKey{}, true), "GET", "/v1/tools", nil, nil, &out)
}

// CallTool carries out one tool call. A call that did not do what was asked
// is a Result with IsError set, not an error.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (tools.Result, error) {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	var out tools.Result
	if err := c.call(ctx, "POST", "/v1/tools/"+url.PathEscape(name), nil, args, &out); err != nil {
		return out, err
	}
	// An argument that the tool of this build has, and the daemon does not
	// know, is one of a later release. Any other is a mistake of the model.
	if m := unknownField.FindStringSubmatch(out.Text); m != nil && out.IsError && out.Code == tools.CodeInvalid && tools.Takes(name, m[1]) {
		out.Text = c.older(ctx, out.Text, m[1])
	}
	return out, nil
}
