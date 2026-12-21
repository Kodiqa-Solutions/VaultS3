package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sendServer runs newHTTPServer with short limits. ended gets the time a handler of
// /big took, however it ended.
func sendServer(t *testing.T, limit time.Duration, overTLS bool) (*httptest.Server, chan time.Duration) {
	t.Helper()
	was := sendTimeout
	sendTimeout = limit
	defer func() { sendTimeout = was }()
	name := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(name, make([]byte, 64<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	ended := make(chan time.Duration, 4)
	mux := http.NewServeMux()
	big := func(wrap func(http.ResponseWriter) io.Writer) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			f, err := os.Open(name)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = f.Close() }()
			w.Header().Set("Content-Length", fmt.Sprint(64<<20))
			start := time.Now()
			_, _ = io.Copy(wrap(w), f)
			ended <- time.Since(start)
		}
	}
	mux.HandleFunc("/big", big(func(w http.ResponseWriter) io.Writer { return w }))
	mux.HandleFunc("/pieces", big(func(w http.ResponseWriter) io.Writer { return struct{ io.Writer }{w} }))
	mux.HandleFunc("/pause", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "one ")
		w.(http.Flusher).Flush()
		time.Sleep(3 * limit)
		_, _ = io.WriteString(w, "two")
	})
	mux.HandleFunc("/buffered", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "kept") // in the buffer until the handler is done
		time.Sleep(3 * limit)
	})
	mux.HandleFunc("/late", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(3 * limit)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) })
	ts := httptest.NewUnstartedServer(nil)
	ts.Config = newHTTPServer("", mux)
	if overTLS {
		ts.EnableHTTP2 = true
		ts.StartTLS()
	} else {
		ts.Start()
	}
	t.Cleanup(ts.Close)
	return ts, ended
}

// request opens a connection and asks for path. stalled gives it a tiny receive
// buffer, so the server meets a client that takes nothing sooner. A client that reads
// keeps a normal one: Linux slows a connection with such a buffer down to a few
// kilobytes per second, which is a stall at these short limits.
func request(t *testing.T, ts *httptest.Server, path string, stalled ...bool) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if len(stalled) > 0 && stalled[0] {
		_ = c.(*net.TCPConn).SetReadBuffer(4 << 10)
	}
	_, _ = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
	return c
}

func TestDownloadNobodyReadsIsEnded(t *testing.T) {
	ts, ended := sendServer(t, 400*time.Millisecond, false)
	for _, path := range []string{"/big", "/pieces"} {
		request(t, ts, path, true)
		select {
		case took := <-ended:
			if took < 300*time.Millisecond {
				t.Errorf("%s: ended after %v, before the limit", path, took)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("%s: still held by a client that reads nothing", path)
		}
	}
}

// A slow client that goes on reading gets everything, long after the limit.
func TestSlowDownloadIsNotCutOff(t *testing.T) {
	ts, ended := sendServer(t, 700*time.Millisecond, false)
	for _, path := range []string{"/big", "/pieces"} {
		c := request(t, ts, path)
		br := bufio.NewReaderSize(c, 256<<10)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		var n int64
		for start := time.Now(); time.Since(start) < 2500*time.Millisecond; time.Sleep(20 * time.Millisecond) {
			m, err := io.CopyN(io.Discard, resp.Body, 256<<10)
			n += m
			if err != nil {
				t.Fatalf("%s: cut off after %d bytes and %v: %v", path, n, time.Since(start), err)
			}
		}
		m, err := io.Copy(io.Discard, resp.Body)
		if n += m; err != nil || n != 64<<20 {
			t.Errorf("%s: %d bytes, %v", path, n, err)
		}
		<-ended
	}
}

// Nothing to send is no stall: a handler that takes its time, a stream with nothing
// new, and a connection that was idle for longer than the limit.
func TestPausesAreNotStalls(t *testing.T) {
	for _, overTLS := range []bool{false, true} {
		ts, _ := sendServer(t, 200*time.Millisecond, overTLS)
		client := ts.Client()
		get := func(method, path, body string, header ...string) string {
			req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			if len(header) > 0 {
				req.Header.Set(header[0], header[1])
			}
			resp, err := client.Do(req)
			if err != nil {
				return err.Error()
			}
			defer func() { _ = resp.Body.Close() }()
			if (resp.ProtoMajor == 2) != overTLS {
				t.Fatalf("protocol %s", resp.Proto)
			}
			b, err := io.ReadAll(resp.Body)
			return fmt.Sprint(resp.StatusCode, " ", string(b), err)
		}
		for i := 0; i < 2; i++ {
			if got := get("GET", "/pause", ""); got != "200 one two<nil>" {
				t.Errorf("TLS %v: a stream with a pause: %s", overTLS, got)
			}
			if got := get("GET", "/buffered", ""); got != "200 kept<nil>" {
				t.Errorf("TLS %v: an answer sent only after the handler: %s", overTLS, got)
			}
			time.Sleep(600 * time.Millisecond) // idle, on the same connection
			if got := get("GET", "/late", ""); got != "204 <nil>" {
				t.Errorf("TLS %v: an answer that took long to prepare: %s", overTLS, got)
			}
			time.Sleep(600 * time.Millisecond)
			if got := get("PUT", "/echo", "body", "Expect", "100-continue"); got != "200 body<nil>" {
				t.Errorf("TLS %v: 100 Continue on a connection that was idle: %s", overTLS, got)
			}
		}
	}
}

// A shutdown waits for a client that reads, and not for one that does not.
func TestShutdownDoesNotWaitForAStalledDownload(t *testing.T) {
	for _, limit := range []time.Duration{time.Hour, 0} { // 0: no limit in normal operation
		t.Run(limit.String(), func(t *testing.T) { shutdownWithAStalledDownload(t, limit) })
	}
}

func shutdownWithAStalledDownload(t *testing.T, limit time.Duration) {
	defer func(d time.Duration) { drainPatience = d }(drainPatience)
	drainPatience = 500 * time.Millisecond
	ts, ended := sendServer(t, limit, false)
	request(t, ts, "/big", true)
	moving := request(t, ts, "/pieces")
	got := make(chan int64, 1)
	go func() {
		br := bufio.NewReaderSize(moving, 256<<10)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			got <- -1
			return
		}
		var n int64
		for {
			m, err := io.CopyN(io.Discard, resp.Body, 1<<20)
			n += m
			if err != nil {
				got <- n
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	}()
	time.Sleep(400 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	if err := ts.Config.Shutdown(ctx); err != nil {
		t.Errorf("shutdown: %v", err)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("shutdown took %v", took)
	}
	if n := <-got; n != 64<<20 {
		t.Errorf("the client that was reading got %d bytes", n)
	}
	<-ended
	<-ended
}

// An HTTP/2 client that takes nothing more of a stream.
func TestStalledHTTP2StreamIsEnded(t *testing.T) {
	ts, ended := sendServer(t, 400*time.Millisecond, true)
	client := ts.Client()
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	resp, err := client.Get(ts.URL + "/big")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	select {
	case <-ended:
	case <-time.After(15 * time.Second):
		t.Fatal("still held by a stream nobody reads")
	}
}

func TestSendTimeoutSetting(t *testing.T) {
	for secs, want := range map[int]int{0: 21600, 60: 60, -1: 0} {
		if got := (config.ServerConfig{SendTimeoutSecs: secs}).EffectiveSendTimeoutSecs(); got != want {
			t.Errorf("send_timeout_secs %d: %d, want %d", secs, got, want)
		}
	}
}

// A client that takes nothing over HTTP/2 at all. The stream's own deadline ended the
// handler here; the connection is bounded as well, in case the reset of a stream
// cannot be sent behind the data of a full connection.
func TestFrozenHTTP2ConnectionIsClosed(t *testing.T) {
	ts, ended := sendServer(t, 500*time.Millisecond, true)
	c, err := tls.Dial("tcp", ts.Listener.Addr().String(), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if c.ConnectionState().NegotiatedProtocol != "h2" {
		t.Skip("no HTTP/2")
	}
	// A client that sets a large window, asks for a stream and then reads nothing.
	tr := &http2Raw{c: c}
	tr.preface()
	tr.request("/big")
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("the handler is still held by a connection nobody reads")
	}
	if ts.Config.HTTP2 == nil || ts.Config.HTTP2.WriteByteTimeout == 0 {
		t.Error("no limit for the connection")
	}
}

// http2Raw speaks just enough HTTP/2 to open a stream and then stop reading.
type http2Raw struct{ c net.Conn }

func (h *http2Raw) frame(typ, flags byte, stream uint32, payload []byte) {
	hdr := []byte{byte(len(payload) >> 16), byte(len(payload) >> 8), byte(len(payload)), typ, flags, byte(stream >> 24), byte(stream >> 16), byte(stream >> 8), byte(stream)}
	_, _ = h.c.Write(append(hdr, payload...))
}

func (h *http2Raw) preface() {
	_, _ = io.WriteString(h.c, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
	h.frame(0x4, 0, 0, []byte{0, 4, 0x7f, 0xff, 0xff, 0xff}) // SETTINGS: initial window as large as allowed
	h.frame(0x8, 0, 0, []byte{0x7f, 0xff, 0x00, 0x00})       // WINDOW_UPDATE for the connection
	h.frame(0x4, 0x1, 0, nil)                                // ack of the server's settings, in advance
}

func (h *http2Raw) request(path string) {
	// HPACK, literals without indexing: :method GET, :scheme https, :path, :authority x
	b := []byte{0x82, 0x87, 0x04, byte(len(path))}
	b = append(b, path...)
	b = append(b, 0x01, 0x01, 'x')
	h.frame(0x1, 0x5, 1, b) // HEADERS, END_STREAM | END_HEADERS
}

// What the server writes itself between two requests on one connection: a client
// that waits for 100 Continue before it sends its body, after a pause longer than
// the limit.
func TestServerAnswersAfterAPauseOnTheSameConnection(t *testing.T) {
	ts, _ := sendServer(t, 200*time.Millisecond, false)
	c := request(t, ts, "/late")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("first answer: %v %v", resp, err)
	}
	time.Sleep(700 * time.Millisecond)
	_, _ = io.WriteString(c, "PUT /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\nExpect: 100-continue\r\n\r\n")
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, "100") {
		t.Fatalf("no 100 Continue: %q %v", line, err)
	}
	_, _ = br.ReadString('\n')
	_, _ = io.WriteString(c, "body")
	resp, err = http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if string(b) != "body" {
		t.Errorf("answer %q", b)
	}
}
