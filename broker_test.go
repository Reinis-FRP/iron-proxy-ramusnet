package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	pb "github.com/Reinis-FRP/iron-proxy-ramusnet/internal/transformv1"
)

const testUser = "fake-user-marker"
const testPass = "fake-password-marker-\"\\"
const actionPrefix = "fake-action-marker-"
const bearerPrefix = "fake-bearer-marker-"
const cookiePrefix = "fake-cookie-marker-"

func fake(t *testing.T, badAction bool) (*upstream, *atomic.Int32) {
	t.Helper()
	var starts, executes atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ramusnet/rest/api/v1/session/init", func(w http.ResponseWriter, r *http.Request) {
		var input map[string]string
		if json.NewDecoder(r.Body).Decode(&input) != nil || input["username"] != testUser {
			http.Error(w, "bad username", 400)
			return
		}
		id := fmt.Sprint(starts.Add(1))
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: cookiePrefix + id, Path: "/ramusnet/", Secure: true})
		action := "rest/api/v1/session/execute/" + actionPrefix + id
		if badAction {
			action = "https://elsewhere.invalid/ramusnet/rest/api/v1/session/execute/invalid"
		}
		json.NewEncoder(w).Encode(map[string]any{"success": true, "actionUrl": action})
	})
	mux.HandleFunc("POST /ramusnet/rest/api/v1/session/execute/{action}", func(w http.ResponseWriter, r *http.Request) {
		executes.Add(1)
		id := strings.TrimPrefix(r.PathValue("action"), actionPrefix)
		c, err := r.Cookie("JSESSIONID")
		var input map[string]string
		if err != nil || c.Value != cookiePrefix+id || json.NewDecoder(r.Body).Decode(&input) != nil || input["password"] != testPass || input["language"] != "lv" {
			http.Error(w, "bad login", 401)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: cookiePrefix + "rotated-" + id, Path: "/ramusnet/", Secure: true})
		json.NewEncoder(w).Encode(map[string]any{"success": true, "token": bearerPrefix + id})
	})
	mux.HandleFunc("GET /ramusnet/loaders/loadJSONtoUserWorkspaces.jsp", func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("JSESSIONID")
		if err != nil {
			http.Error(w, "missing session", 401)
			return
		}
		id := strings.TrimPrefix(c.Value, cookiePrefix+"rotated-")
		if r.Header.Get("Authorization") != "Bearer "+bearerPrefix+id || r.URL.RawQuery != "node=root" {
			http.Error(w, "session mismatch", 403)
			return
		}
		fmt.Fprintf(w, `[{"text":"<b>Workspace %s</b>","workspaceId":%s,"serverDataSourceId":17,"internal":"%s"}]`, id, id, bearerPrefix+id)
	})
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	base, _ := url.Parse(server.URL + "/ramusnet/")
	return &upstream{base, server.Client().Transport, testUser, testPass}, &executes
}

func beginLease(t *testing.T, b *broker) (net.Conn, *bufio.Reader) {
	t.Helper()
	client, server := net.Pipe()
	go b.serveLease(server)
	t.Cleanup(func() { client.Close() })
	return client, bufio.NewReader(client)
}

func mint(t *testing.T, c net.Conn, r *bufio.Reader, op string) string {
	t.Helper()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := fmt.Fprintln(c, op); err != nil {
		t.Fatal(err)
	}
	token, err := r.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(token)
}

func invoke(b *broker, op, key string) *pb.HttpResponse {
	req := &pb.HttpRequest{Host: virtualHost, Method: "POST", Url: "/" + op, Headers: map[string]*pb.HeaderValues{ticketHeader: {Values: []string{key}}}}
	ctx := &pb.TransformContext{Sni: virtualHost, Tunnel: &pb.TunnelInfo{Target: virtualHost + ":443"}}
	result, _ := b.TransformRequest(context.Background(), &pb.TransformRequestRequest{Context: ctx, Request: req})
	return result.Response
}

func TestLease(t *testing.T) {
	up, _ := fake(t, false)
	b := newBroker(up, time.Minute)
	c, r := beginLease(t, b)
	c2, r2 := beginLease(t, b)
	key := mint(t, c, r, "open")
	if invoke(b, "open", key).StatusCode != 200 || invoke(b, "open", key).StatusCode != 403 {
		t.Fatal("one-shot open")
	}
	if invoke(b, "workspaces", mint(t, c2, r2, "workspaces")).StatusCode != 403 {
		t.Fatal("second lease inherited login")
	}
	if invoke(b, "workspaces", mint(t, c, r, "open")).StatusCode != 403 {
		t.Fatal("wrong operation allowed")
	}
	if invoke(b, "open", mint(t, c, r, "open")).StatusCode != 403 {
		t.Fatal("automatic re-login allowed")
	}
	key = mint(t, c, r, "workspaces")
	c.Close()
	deadline := time.Now().Add(time.Second)
	for {
		b.mu.Lock()
		_, exists := b.tickets[key]
		b.mu.Unlock()
		if !exists {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not revoked")
		}
		time.Sleep(time.Millisecond)
	}
	if invoke(b, "workspaces", key).StatusCode != 403 {
		t.Fatal("closed lease accepted")
	}
}

func TestExpiry(t *testing.T) {
	b := newBroker(nil, 30*time.Millisecond)
	c, r := beginLease(t, b)
	key := mint(t, c, r, "workspaces")
	if _, err := r.ReadByte(); err != io.EOF {
		t.Fatalf("expected expiry: %v", err)
	}
	if invoke(b, "workspaces", key).StatusCode != 403 {
		t.Fatal("expired ticket accepted")
	}
}

func TestCrossOrigin(t *testing.T) {
	up, posts := fake(t, true)
	if up.newSession().login(context.Background()) == nil || posts.Load() != 0 {
		t.Fatal("invalid action accepted")
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func wireProbe(t *testing.T, client *http.Client, op, ticket string, want int) {
	t.Helper()
	req, err := http.NewRequest("POST", "https://"+virtualHost+"/"+op, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ticket != "" {
		req.Header.Set(ticketHeader, ticket)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != want {
		t.Errorf("%s returned %d, expected %d", op, resp.StatusCode, want)
	}
	if len(resp.Header.Values("Set-Cookie")) != 0 || len(resp.Header.Values("Authorization")) != 0 {
		t.Error("credential header reached helper")
	}
	wire := fmt.Sprint(resp.Header) + string(data)
	for _, marker := range []string{testUser, "fake-password-marker", actionPrefix, bearerPrefix, cookiePrefix, ticket} {
		if marker != "" && strings.Contains(wire, marker) {
			t.Fatal("sensitive marker reached helper")
		}
	}
}

func TestIronProxyWorkspaces(t *testing.T) {
	proxy, err := exec.LookPath("iron-proxy")
	if err != nil {
		t.Skip("requires iron-proxy on PATH")
	}
	dir, err := os.MkdirTemp("", "ramus-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	up, posts := fake(t, false)
	b := newBroker(up, time.Minute)
	transform, err := listen(filepath.Join(dir, "transform.sock"))
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	pb.RegisterTransformServiceServer(g, b)
	go g.Serve(transform)
	defer g.Stop()
	leases, err := listen(filepath.Join(dir, "lease.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer leases.Close()
	go func() {
		for {
			c, err := leases.Accept()
			if err != nil {
				return
			}
			go b.serveLease(c)
		}
	}()
	if err := exec.Command(proxy, "generate-ca", "-alg", "ed25519", "-outdir", dir).Run(); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	config := fmt.Sprintf(`
dns: {enabled: false}
proxy:
  tunnel_listen: "127.0.0.1:%d"
  http_listen: "127.0.0.1:0"
  https_listen: "127.0.0.1:0"
metrics: {listen: "127.0.0.1:0"}
tls: {mode: mitm, ca_cert: "%s/ca.crt", ca_key: "%s/ca.key"}
transforms:
  - name: allowlist
    config:
      rules:
        - {host: ramusnet-session.invalid, methods: ["CONNECT"]}
        - {host: ramusnet-session.invalid, methods: ["POST"], paths: ["/open", "/workspaces"]}
  - name: grpc
    config:
      name: ramusnet
      target: "unix://%s/transform.sock"
      rules: [{host: ramusnet-session.invalid, methods: ["POST"]}]
`, port, dir, dir, dir)
	configPath := filepath.Join(dir, "proxy.yaml")
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	var observedTickets []string
	child := exec.Command(proxy, "-config", configPath)
	child.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
	child.Stdout = &logs
	child.Stderr = &logs
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		child.Process.Kill()
		child.Wait()
		if !strings.Contains(logs.String(), virtualHost) || !strings.Contains(logs.String(), "/workspaces") {
			t.Error("expected proxy request audit entries")
		}
		for _, s := range append([]string{testUser, "fake-password-marker", bearerPrefix, cookiePrefix, actionPrefix}, observedTickets...) {
			if strings.Contains(logs.String(), s) {
				t.Error("proxy logged synthetic credential")
			}
		}
	}()
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(6 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("test proxy unavailable")
		}
		time.Sleep(50 * time.Millisecond)
	}
	type output struct {
		data []byte
		err  error
	}
	done := make(chan output, 2)
	for i := 0; i < 2; i++ {
		go func() {
			cmd := exec.Command("python3", "-B", "workspaces.py", "--lease-socket", leases.Addr().String(), "--proxy-port", fmt.Sprint(port), "--ca", filepath.Join(dir, "ca.crt"))
			cmd.Env = child.Env
			data, err := cmd.CombinedOutput()
			done <- output{data, err}
		}()
	}
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		res := <-done
		if res.err != nil {
			t.Error("client failed:", string(res.data))
			continue
		}
		var rows []workspace
		if json.Unmarshal(res.data, &rows) != nil || len(rows) != 1 {
			t.Error("invalid workspace list")
			continue
		}
		id := string(rows[0].ID)
		if rows[0].Name != "Workspace "+id || string(rows[0].Source) != "17" {
			t.Error("invalid workspace")
		}
		seen[id] = true
		for _, s := range []string{testUser, "fake-password-marker", actionPrefix, bearerPrefix, cookiePrefix} {
			if bytes.Contains(res.data, []byte(s)) {
				t.Error("client received synthetic credential")
			}
		}
	}
	if posts.Load() != 2 || !seen["1"] || !seen["2"] {
		t.Errorf("workspace isolation or login count failed (%d logins)", posts.Load())
	}
	pool := x509.NewCertPool()
	pem, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil || !pool.AppendCertsFromPEM(pem) {
		t.Fatal("test CA unavailable")
	}
	pu, _ := url.Parse("http://" + addr)
	tr := &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: pool}}
	defer tr.CloseIdleConnections()
	raw := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	wireProbe(t, raw, "open", "", 403)
	wireProbe(t, raw, "unconfigured", "", 403)
	lc, err := net.Dial("unix", leases.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer lc.Close()
	rd := bufio.NewReader(lc)
	openTicket := mint(t, lc, rd, "open")
	observedTickets = append(observedTickets, openTicket)
	wireProbe(t, raw, "open", openTicket, 200)
	wireProbe(t, raw, "open", openTicket, 403)
	listTicket := mint(t, lc, rd, "workspaces")
	observedTickets = append(observedTickets, listTicket)
	wireProbe(t, raw, "workspaces", listTicket, 200)
	if posts.Load() != 3 {
		t.Fatal("refused operation caused upstream login")
	}

}
