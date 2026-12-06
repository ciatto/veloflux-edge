package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testEdge builds an edge pointed at a local control-plane stub.
func testEdge(t *testing.T, handler http.HandlerFunc) (*edge, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	e := newEdge(Config{
		ControlPlaneURL: srv.URL,
		EnrollmentToken: "enroll-token",
		NodeToken:       "node-token",
		Cluster:         "test-cluster",
		NodeName:        "test-node",
	})
	return e, srv
}

// statusEdge builds an edge whose control plane always answers status.
func statusEdge(t *testing.T, status int) *edge {
	t.Helper()
	e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	})
	e.nodeID.Store("node-1")
	return e
}

// configEdge builds an edge whose control plane serves snap as its config.
func configEdge(t *testing.T, snap Snapshot) *edge {
	t.Helper()
	e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
		serveConfigHeartbeat(t, w, r, snap, false)
	})
	e.nodeID.Store("node-1")
	return e
}

// serveConfigHeartbeat answers /api/edge/config with snap and
// /api/edge/heartbeat with 200, failing the test on any other path.
// With failConfig it answers config with 500 instead.
func serveConfigHeartbeat(t *testing.T, w http.ResponseWriter, r *http.Request, snap Snapshot, failConfig bool) {
	t.Helper()
	switch r.URL.Path {
	case "/api/edge/config":
		if failConfig {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, snap)
	case "/api/edge/heartbeat":
		w.WriteHeader(http.StatusOK)
	default:
		t.Fatalf("unexpected path %s", r.URL.Path)
	}
}

// readyGet calls the ready handler and returns the recorder.
func readyGet(e *edge) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.ready(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return rec
}

// proxyGet proxies a GET for host and returns the recorder.
func proxyGet(e *edge, host string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "https://"+host+"/", nil)
	req.Host = host
	e.proxy(rec, req)
	return rec
}

// echoUpstream serves "upstream-ok" for every request.
func echoUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "upstream-ok")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// deadUpstreamURL returns the URL of a server that is already closed.
func deadUpstreamURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close()
	return srv.URL
}

// edgeWithSnapshot builds an edge with a node id and a host snapshot.
func edgeWithSnapshot(t *testing.T, configs map[string]DynamicConfig) *edge {
	t.Helper()
	e := newEdge(Config{NodeName: "test-node"})
	e.nodeID.Store("node-1")
	e.snapshot.Store(&Snapshot{ByHost: configs})
	return e
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func setValidEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CONTROL_PLANE_URL", "https://cp.example")
	t.Setenv("EDGE_TOKEN", "enroll")
	t.Setenv("EDGE_NODE_TOKEN", "node-token")
	t.Setenv("EDGE_NODE_ID", "node-1")
	t.Setenv("EDGE_CLUSTER", "cluster-1")
	t.Setenv("EDGE_NODE_NAME", "node-a")
	t.Setenv("PORT", "")
}

func TestLoadConfig(t *testing.T) {
	t.Run("valid defaults port 8080", func(t *testing.T) {
		setValidEnv(t)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Port != "8080" || cfg.NodeID != "node-1" || cfg.Cluster != "cluster-1" {
			t.Fatalf("cfg=%+v", cfg)
		}
	})
	t.Run("custom port and trims control plane slash", func(t *testing.T) {
		setValidEnv(t)
		t.Setenv("CONTROL_PLANE_URL", "https://cp.example/")
		t.Setenv("PORT", "9090")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Port != "9090" || cfg.ControlPlaneURL != "https://cp.example" {
			t.Fatalf("cfg=%+v", cfg)
		}
	})
	for _, tc := range []struct {
		name string
		env  string
	}{
		{name: "invalid port", env: "PORT"},
		{name: "missing control plane", env: "CONTROL_PLANE_URL"},
		{name: "missing node token", env: "EDGE_NODE_TOKEN"},
		{name: "missing cluster", env: "EDGE_CLUSTER"},
		{name: "missing node name", env: "EDGE_NODE_NAME"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setValidEnv(t)
			if tc.env == "PORT" {
				t.Setenv("PORT", "not-a-port")
			} else {
				t.Setenv(tc.env, "")
			}
			if _, err := loadConfig(); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
	t.Run("node id without enrollment token is allowed", func(t *testing.T) {
		setValidEnv(t)
		t.Setenv("EDGE_NODE_ID", "")
		t.Setenv("EDGE_TOKEN", "")
		if _, err := loadConfig(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestDoJSONHeaders(t *testing.T) {
	var gotAuth, gotAccept, gotNode, gotIngress, gotCT string
	var gotMethod string
	e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotNode = r.Header.Get("X-Edge-Node-ID")
		gotIngress = r.Header.Get("X-VeloFlux-Managed-Ingress")
		gotCT = r.Header.Get("Content-Type")
		gotMethod = r.Method
		w.WriteHeader(http.StatusOK)
	})
	ctx := context.Background()
	resp, err := e.doJSON(ctx, http.MethodPost, "/api/edge/heartbeat", "node-token", []byte("{}"), "node-9")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotAuth != "Bearer node-token" || gotAccept != "application/json" || gotNode != "node-9" || gotIngress != "true" || gotCT != "application/json" || gotMethod != http.MethodPost {
		t.Fatalf("headers auth=%q accept=%q node=%q ingress=%q ct=%q method=%q", gotAuth, gotAccept, gotNode, gotIngress, gotCT, gotMethod)
	}
	resp, err = e.doJSON(ctx, http.MethodGet, "/api/edge/config", "node-token", nil, "node-9")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotCT != "" {
		t.Fatalf("GET without body must not set Content-Type, got %q", gotCT)
	}
}

func TestDoJSONBadURL(t *testing.T) {
	e := newEdge(Config{ControlPlaneURL: "://bad", NodeToken: "x"})
	if _, err := e.doJSON(context.Background(), http.MethodGet, "/x", "x", nil, ""); err == nil {
		t.Fatal("expected error for bad control-plane URL")
	}
}

func TestReattach(t *testing.T) {
	t.Run("success stores node id", func(t *testing.T) {
		e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, identityResponse{NodeID: " node-42 "})
		})
		if err := e.reattach(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := e.currentNodeID(); got != "node-42" {
			t.Fatalf("node=%q", got)
		}
	})
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound} {
		t.Run("not found maps to errNodeNotFound", func(t *testing.T) {
			e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			})
			if err := e.reattach(context.Background()); !errors.Is(err, errNodeNotFound) {
				t.Fatalf("err=%v", err)
			}
		})
	}
	t.Run("server error", func(t *testing.T) {
		e := statusEdge(t, http.StatusInternalServerError)
		if err := e.reattach(context.Background()); err == nil || !strings.Contains(err.Error(), "reattach failed") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("empty node id", func(t *testing.T) {
		e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, identityResponse{NodeID: "  "})
		})
		if err := e.reattach(context.Background()); err == nil {
			t.Fatal("expected empty node_id error")
		}
	})
	t.Run("bad json", func(t *testing.T) {
		e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "{bad")
		})
		if err := e.reattach(context.Background()); err == nil {
			t.Fatal("expected decode error")
		}
	})
	t.Run("unreachable control plane", func(t *testing.T) {
		e := newEdge(Config{ControlPlaneURL: "http://127.0.0.1:1", NodeToken: "x", Cluster: "c", NodeName: "n"})
		if err := e.reattach(context.Background()); err == nil {
			t.Fatal("expected transport error")
		}
	})
}

func TestRegister(t *testing.T) {
	t.Run("created stores node id", func(t *testing.T) {
		e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/edge/register" {
				t.Fatalf("unexpected path %s", r.URL.Path)
			}
			writeJSON(w, http.StatusCreated, identityResponse{NodeID: "node-new"})
		})
		if err := e.register(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := e.currentNodeID(); got != "node-new" {
			t.Fatalf("node=%q", got)
		}
	})
	t.Run("conflict falls back to reattach", func(t *testing.T) {
		e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/edge/register":
				w.WriteHeader(http.StatusConflict)
			case "/api/edge/reattach":
				writeJSON(w, http.StatusOK, identityResponse{NodeID: "node-race-winner"})
			default:
				t.Fatalf("unexpected path %s", r.URL.Path)
			}
		})
		if err := e.register(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := e.currentNodeID(); got != "node-race-winner" {
			t.Fatalf("node=%q", got)
		}
	})
	t.Run("server error and empty id", func(t *testing.T) {
		e := statusEdge(t, http.StatusBadGateway)
		if err := e.register(context.Background()); err == nil {
			t.Fatal("expected registration error")
		}
		e2, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, identityResponse{NodeID: ""})
		})
		if err := e2.register(context.Background()); err == nil {
			t.Fatal("expected empty node_id error")
		}
	})
}

func TestBootstrap(t *testing.T) {
	controlPlane := func(t *testing.T, mode string) (*edge, *httptest.Server) {
		t.Helper()
		return testEdge(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/edge/reattach":
				if mode == "reattach-404" || mode == "reattach-500" {
					if mode == "reattach-404" {
						w.WriteHeader(http.StatusNotFound)
					} else {
						w.WriteHeader(http.StatusInternalServerError)
					}
					return
				}
				writeJSON(w, http.StatusOK, identityResponse{NodeID: "node-boot"})
			case "/api/edge/register":
				writeJSON(w, http.StatusCreated, identityResponse{NodeID: "node-reg"})
			case "/api/edge/config", "/api/edge/heartbeat":
				serveConfigHeartbeat(t, w, r, Snapshot{
					ByHost: map[string]DynamicConfig{"demo.sendbot.chat": {DefaultUpstream: strptr("https://up.example")}},
				}, mode == "config-500")
			default:
				t.Fatalf("unexpected path %s", r.URL.Path)
			}
		})
	}

	t.Run("node already known syncs and heartbeats", func(t *testing.T) {
		e, _ := controlPlane(t, "ok")
		e.nodeID.Store("node-known")
		if err := e.bootstrap(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := e.currentSnapshot().ByHost["demo.sendbot.chat"].DefaultUpstream; got == nil || *got != "https://up.example" {
			t.Fatalf("snapshot not stored: %+v", e.currentSnapshot())
		}
	})
	t.Run("missing node without enrollment fails", func(t *testing.T) {
		e, _ := controlPlane(t, "reattach-404")
		e.cfg.EnrollmentToken = ""
		if err := e.bootstrap(context.Background()); err == nil || !strings.Contains(err.Error(), "enrollment credential is missing") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("missing node enrolls via register", func(t *testing.T) {
		e, _ := controlPlane(t, "reattach-404")
		if err := e.bootstrap(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := e.currentNodeID(); got != "node-reg" {
			t.Fatalf("node=%q", got)
		}
	})
	t.Run("reattach server error propagates", func(t *testing.T) {
		e, _ := controlPlane(t, "reattach-500")
		if err := e.bootstrap(context.Background()); err == nil {
			t.Fatal("expected bootstrap error")
		}
	})
	t.Run("config sync failure propagates", func(t *testing.T) {
		e, _ := controlPlane(t, "config-500")
		e.nodeID.Store("node-known")
		if err := e.bootstrap(context.Background()); err == nil {
			t.Fatal("expected config sync error")
		}
	})
}

func TestSyncConfig(t *testing.T) {
	t.Run("normalizes host keys and defaults nil maps", func(t *testing.T) {
		e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, Snapshot{
				ByHost: map[string]DynamicConfig{"EXAMPLE.COM:443": {DefaultUpstream: strptr("https://up.example")}},
			})
		})
		e.nodeID.Store("node-1")
		if err := e.syncConfig(context.Background()); err != nil {
			t.Fatal(err)
		}
		snap := e.currentSnapshot()
		if snap.ByTenant == nil || snap.HostTenant == nil {
			t.Fatal("nil maps were not defaulted")
		}
		if _, ok := snap.ByHost["example.com"]; !ok {
			t.Fatalf("host key not normalized: %v", snap.ByHost)
		}
	})
	t.Run("empty node id", func(t *testing.T) {
		e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
		if err := e.syncConfig(context.Background()); !errors.Is(err, errNodeNotFound) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("server error and bad json", func(t *testing.T) {
		e := statusEdge(t, http.StatusBadGateway)
		if err := e.syncConfig(context.Background()); err == nil {
			t.Fatal("expected sync error")
		}
		e2, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "{bad")
		})
		e2.nodeID.Store("node-1")
		if err := e2.syncConfig(context.Background()); err == nil {
			t.Fatal("expected decode error")
		}
	})
}

func TestHeartbeat(t *testing.T) {
	e, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	e.nodeID.Store("node-1")
	if err := e.heartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}
	e2 := statusEdge(t, http.StatusInternalServerError)
	if err := e2.heartbeat(context.Background()); err == nil {
		t.Fatal("expected heartbeat error")
	}
	e3, _ := testEdge(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	if err := e3.heartbeat(context.Background()); !errors.Is(err, errNodeNotFound) {
		t.Fatalf("err=%v", err)
	}
}

func TestReady(t *testing.T) {
	readyEdge := func() *edge {
		e := newEdge(Config{NodeName: "n"})
		e.nodeID.Store("node-1")
		e.snapshot.Store(&Snapshot{ByHost: map[string]DynamicConfig{"a.example": {}}})
		return e
	}
	t.Run("ready", func(t *testing.T) {
		rec := readyGet(readyEdge())
		if rec.Code != http.StatusOK || rec.Body.String() != "ready\n" {
			t.Fatalf("code=%d body=%q", rec.Code, rec.Body.String())
		}
	})
	t.Run("not ready when control plane unreachable", func(t *testing.T) {
		e := newEdge(Config{ControlPlaneURL: "http://127.0.0.1:1", NodeToken: "x", Cluster: "c", NodeName: "n"})
		if rec := readyGet(e); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("code=%d", rec.Code)
		}
	})
	t.Run("bootstraps on demand then ready", func(t *testing.T) {
		e := configEdge(t, Snapshot{ByHost: map[string]DynamicConfig{"a.example": {}}})
		if rec := readyGet(e); rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q", rec.Code, rec.Body.String())
		}
	})
	t.Run("stays not ready when config comes back empty", func(t *testing.T) {
		e := configEdge(t, Snapshot{})
		if rec := readyGet(e); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("code=%d", rec.Code)
		}
	})
}

func TestProxyUnknownHost(t *testing.T) {
	upstream := echoUpstream(t)
	e := edgeWithSnapshot(t, map[string]DynamicConfig{"a.example": {DefaultUpstream: strptr(upstream.URL)}})
	if rec := proxyGet(e, "nope.example"); rec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("code=%d", rec.Code)
	}
}

func TestProxyNoUpstream(t *testing.T) {
	e := edgeWithSnapshot(t, map[string]DynamicConfig{"a.example": {}})
	if rec := proxyGet(e, "a.example"); rec.Code != http.StatusBadGateway {
		t.Fatalf("code=%d", rec.Code)
	}
}

func TestProxyInvalidUpstream(t *testing.T) {
	e := edgeWithSnapshot(t, map[string]DynamicConfig{"a.example": {DefaultUpstream: strptr("ftp://nope.example")}})
	rec := proxyGet(e, "a.example")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "upstream unavailable") {
		t.Fatalf("code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestProxyFailoverToSecondUpstream(t *testing.T) {
	upstream := echoUpstream(t)
	cfg := DynamicConfig{Routes: []RouteRule{{Path: "/*", Upstreams: []string{deadUpstreamURL(t), upstream.URL}, Strategy: "failover"}}}
	e := edgeWithSnapshot(t, map[string]DynamicConfig{"a.example": cfg})
	rec := proxyGet(e, "a.example")
	if rec.Code != http.StatusOK || rec.Body.String() != "upstream-ok" {
		t.Fatalf("code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestProxyRoundRobinAlternates(t *testing.T) {
	var hitsA, hitsB int
	upA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hitsA++; _, _ = io.WriteString(w, "A") }))
	defer upA.Close()
	upB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hitsB++; _, _ = io.WriteString(w, "B") }))
	defer upB.Close()
	cfg := DynamicConfig{Routes: []RouteRule{{Path: "/*", Upstreams: []string{upA.URL, upB.URL}, Strategy: "round_robin"}}}
	e := edgeWithSnapshot(t, map[string]DynamicConfig{"a.example": cfg})
	for i := 0; i < 2; i++ {
		if rec := proxyGet(e, "a.example"); rec.Code != http.StatusOK {
			t.Fatalf("request %d code=%d", i, rec.Code)
		}
	}
	if hitsA != 1 || hitsB != 1 {
		t.Fatalf("hitsA=%d hitsB=%d", hitsA, hitsB)
	}
}

func TestProxyNotReadyWhenBootstrapFails(t *testing.T) {
	e := newEdge(Config{ControlPlaneURL: "http://127.0.0.1:1", NodeToken: "x", Cluster: "c", NodeName: "n"})
	if rec := proxyGet(e, "a.example"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d", rec.Code)
	}
}

func TestProxyBootstrapsOnDemand(t *testing.T) {
	upstream := echoUpstream(t)
	e := configEdge(t, Snapshot{ByHost: map[string]DynamicConfig{"a.example": {DefaultUpstream: strptr(upstream.URL)}}})
	rec := proxyGet(e, "a.example")
	if rec.Code != http.StatusOK || rec.Body.String() != "upstream-ok" {
		t.Fatalf("code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestServeTargetError(t *testing.T) {
	e := newEdge(Config{NodeName: "n"})
	target, err := parseURL(deadUpstreamURL(t))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "https://a.example/", nil)
	if err := e.serveTarget(httptest.NewRecorder(), req, target, DynamicConfig{}); err == nil {
		t.Fatal("expected proxy error for dead upstream")
	}
}

func TestServeTargetDirectorOptions(t *testing.T) {
	var gotHost string
	var gotUA string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotUA = r.Header.Get("User-Agent")
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	e := newEdge(Config{NodeName: "n"}) // no node id: no X-VeloFlux-Edge-ID header
	preserve := true
	ua := "  " // blank: must not override User-Agent
	emptyHeader := "   "
	cfg := DynamicConfig{PreserveHost: &preserve, UpstreamUserAgent: &ua, CustomDomainHeader: &emptyHeader}
	target, _ := parseURL(upstream.URL)
	req := httptest.NewRequest(http.MethodGet, "https://a.example/some", nil)
	req.Host = "a.example"
	req.Header.Set("User-Agent", "orig-agent")
	rec := httptest.NewRecorder()
	if err := e.serveTarget(rec, req, target, cfg); err != nil {
		t.Fatal(err)
	}
	if gotHost != "a.example" {
		t.Fatalf("preserve host failed: %q", gotHost)
	}
	if gotUA != "orig-agent" {
		t.Fatalf("blank UpstreamUserAgent must not override, got %q", gotUA)
	}
	if rec.Header().Get("X-VeloFlux-Edge-ID") != "" {
		t.Fatal("edge id header must be absent without node id")
	}
}

func TestControlLoopExitsOnCancel(t *testing.T) {
	e := newEdge(Config{NodeName: "n"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { e.controlLoop(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("controlLoop did not exit on cancelled context")
	}
}

func TestCurrentSnapshotZeroEdge(t *testing.T) {
	e := &edge{}
	if got := e.currentNodeID(); got != "" {
		t.Fatalf("node=%q", got)
	}
	if snap := e.currentSnapshot(); snap == nil || snap.ByHost == nil {
		t.Fatalf("snapshot=%+v", snap)
	}
	e.nodeID.Store(42) // wrong type: must be ignored
	if got := e.currentNodeID(); got != "" {
		t.Fatalf("node=%q", got)
	}
	e.snapshot.Store("not-a-snapshot")
	if snap := e.currentSnapshot(); snap == nil || snap.ByHost == nil {
		t.Fatalf("snapshot=%+v", snap)
	}
}

func TestNewEdgeDefaults(t *testing.T) {
	e := newEdge(Config{NodeName: "n", NodeID: "node-7"})
	if got := e.currentNodeID(); got != "node-7" {
		t.Fatalf("node=%q", got)
	}
	if snap := e.currentSnapshot(); snap == nil || snap.ByHost == nil {
		t.Fatal("snapshot not initialized")
	}
}

func TestDecodeIdentity(t *testing.T) {
	rec := httptest.NewRecorder()
	_, _ = io.WriteString(rec, `{"node_id":"node-x"}`)
	resp := rec.Result()
	id, err := decodeIdentity(resp)
	if err != nil || id != "node-x" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	rec = httptest.NewRecorder()
	_, _ = io.WriteString(rec, `{"node_id":""}`)
	if _, err := decodeIdentity(rec.Result()); err == nil {
		t.Fatal("expected empty id error")
	}
	rec = httptest.NewRecorder()
	_, _ = io.WriteString(rec, `{bad`)
	if _, err := decodeIdentity(rec.Result()); err == nil {
		t.Fatal("expected decode error")
	}
}

func TestSelectTargets(t *testing.T) {
	up := strptr("https://up.example")
	base := DynamicConfig{
		Routes: []RouteRule{
			{Path: "/api/*", Upstreams: []string{" https://api.example ", ""}, Strategy: "failover"},
			{Path: "/exact", Upstreams: []string{"https://exact.example"}},
		},
		HostUpstreams:   map[string][]string{"a.example": {"https://host.example"}},
		DefaultUpstream: up,
	}
	for _, tc := range []struct {
		name     string
		cfg      DynamicConfig
		host     string
		path     string
		want     []string
		strategy string
	}{
		{name: "route prefix wins", cfg: base, host: "a.example", path: "/api/users", want: []string{"https://api.example"}, strategy: "failover"},
		{name: "route exact wins", cfg: base, host: "a.example", path: "/exact", want: []string{"https://exact.example"}, strategy: ""},
		{name: "host upstreams next", cfg: base, host: "a.example", path: "/other", want: []string{"https://host.example"}, strategy: "round_robin"},
		{name: "default upstream last", cfg: DynamicConfig{DefaultUpstream: up}, host: "a.example", path: "/other", want: []string{"https://up.example"}, strategy: "single"},
		{name: "nothing configured", cfg: DynamicConfig{}, host: "a.example", path: "/x", want: nil, strategy: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targets, strategy := selectTargets(tc.cfg, tc.host, tc.path)
			if len(targets) != len(tc.want) || strategy != tc.strategy {
				t.Fatalf("targets=%v strategy=%q want %v/%q", targets, strategy, tc.want, tc.strategy)
			}
			for i := range targets {
				if targets[i] != tc.want[i] {
					t.Fatalf("targets=%v want %v", targets, tc.want)
				}
			}
		})
	}
}

func TestPathMatchesCases(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		path    string
		want    bool
	}{
		{"", "/x", true},
		{"*", "/anything/here", true},
		{"/*", "/anything/here", true},
		{"/", "/anything/here", true},
		{"/api/*", "/api/x", true},
		{"/api/*", "/other", false},
		{"/exact", "/exact", true},
		{"/exact", "/exact/", false},
	} {
		if got := pathMatches(tc.pattern, tc.path); got != tc.want {
			t.Fatalf("pathMatches(%q, %q)=%v want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestCleanTargets(t *testing.T) {
	if got := cleanTargets([]string{"", "  ", "a", "b "}); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("cleanTargets=%v", got)
	}
}

func TestNormalizeHostCases(t *testing.T) {
	for in, want := range map[string]string{
		"EXAMPLE.COM:443": "example.com",
		"example.com.":    "example.com",
		"  Foo.Bar:8080 ": "foo.bar",
		"plain.example":   "plain.example",
		"":                "",
	} {
		if got := normalizeHost(in); got != want {
			t.Fatalf("normalizeHost(%q)=%q want %q", in, got, want)
		}
	}
}

func TestCachePolicyPublicCases(t *testing.T) {
	for policy, want := range map[string]bool{
		"public":              true,
		"PUBLIC, max-age=1":   true,
		"public, no-store":    false,
		"private":             false,
		"":                    false,
		"  ":                  false,
		"max-age=60":          false,
		"public, private":     false,
		"no-store, public":    false,
		"public, max-age=60":  true,
		"s-maxage=10, public": true,
		"public; foo=bar":     false,
	} {
		if got := cachePolicyPublic(policy); got != want {
			t.Fatalf("cachePolicyPublic(%q)=%v want %v", policy, got, want)
		}
	}
}

func TestSanitizeCacheTagCases(t *testing.T) {
	for in, want := range map[string]string{
		"Demo.Sendbot.Chat": "demo-sendbot-chat",
		"a_b.c":             "a-b-c",
		"":                  "",
		"---a---":           "a",
		"a--b":              "a--b",
	} {
		if got := sanitizeCacheTag(in); got != want {
			t.Fatalf("sanitizeCacheTag(%q)=%q want %q", in, got, want)
		}
	}
}

func TestLookupHostConfigStarAndEmpty(t *testing.T) {
	star := DynamicConfig{DefaultUpstream: strptr("https://star.example")}
	configs := map[string]DynamicConfig{"*": star, "other.com": {DefaultUpstream: strptr("https://other.example")}}
	if got, ok := lookupHostConfig(configs, "anything.example"); !ok || *got.DefaultUpstream != "https://star.example" {
		t.Fatalf("star did not match: %+v ok=%v", got, ok)
	}
	if _, ok := lookupHostConfig(configs, ""); ok {
		t.Fatal("empty host must not match")
	}
	if _, ok := lookupHostConfig(map[string]DynamicConfig{}, "a.example"); ok {
		t.Fatal("empty configs must not match")
	}
	// Longer wildcard wins over star.
	wild := DynamicConfig{DefaultUpstream: strptr("https://wild.example")}
	configs2 := map[string]DynamicConfig{"*": star, "*.sendbot.chat": wild}
	if got, ok := lookupHostConfig(configs2, "demo.sendbot.chat"); !ok || *got.DefaultUpstream != "https://wild.example" {
		t.Fatalf("longer wildcard did not win: %+v ok=%v", got, ok)
	}
	// Wildcard must not match the bare suffix (no star here).
	if _, ok := lookupHostConfig(map[string]DynamicConfig{"*.sendbot.chat": wild}, "sendbot.chat"); ok {
		t.Fatal("wildcard must not match bare suffix")
	}
}

func TestWildcardMatchLen(t *testing.T) {
	if _, ok := wildcardMatchLen("plain.example", "plain.example"); ok {
		t.Fatal("plain pattern must not match as wildcard")
	}
	if _, ok := wildcardMatchLen("*.example", "a.b.example"); ok {
		t.Fatal("nested label must not match")
	}
	if _, ok := wildcardMatchLen("*.example", "example"); ok {
		t.Fatal("bare suffix must not match")
	}
	if n, ok := wildcardMatchLen("*.example", "a.example"); !ok || n != len("*.example") {
		t.Fatalf("n=%d ok=%v", n, ok)
	}
}

func TestParseUpstreamTarget(t *testing.T) {
	if _, err := parseUpstreamTarget("https://up.example/x"); err != nil {
		t.Fatalf("valid: %v", err)
	}
	for _, raw := range []string{"ftp://up.example", "https://", "://bad", "%zz"} {
		if _, err := parseUpstreamTarget(raw); err == nil {
			t.Fatalf("expected error for %q", raw)
		}
	}
}

func TestApplyVercelCDNPolicyGuards(t *testing.T) {
	applyVercelCDNPolicy(nil, httptest.NewRequest(http.MethodGet, "https://a.example/", nil))
	applyVercelCDNPolicy(&http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, nil)
	// POST is not cacheable.
	req := httptest.NewRequest(http.MethodPost, "https://a.example/", nil)
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{http.CanonicalHeaderKey("CDN-Cache-Control"): []string{"public, max-age=10"}}}
	applyVercelCDNPolicy(resp, req)
	if got := resp.Header.Get("Vercel-CDN-Cache-Control"); got != "" {
		t.Fatalf("POST got policy %q", got)
	}
	// Non-200 is not cacheable.
	req = httptest.NewRequest(http.MethodGet, "https://a.example/", nil)
	resp = &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{http.CanonicalHeaderKey("CDN-Cache-Control"): []string{"public, max-age=10"}}}
	applyVercelCDNPolicy(resp, req)
	if got := resp.Header.Get("Vercel-CDN-Cache-Control"); got != "" {
		t.Fatalf("404 got policy %q", got)
	}
	// Generic header is the fallback; VeloFlux header wins over Cloudflare.
	req = httptest.NewRequest(http.MethodGet, "https://a.example/", nil)
	resp = &http.Response{StatusCode: http.StatusOK, Header: http.Header{http.CanonicalHeaderKey("CDN-Cache-Control"): []string{"public, max-age=5"}}}
	applyVercelCDNPolicy(resp, req)
	if got := resp.Header.Get("Vercel-CDN-Cache-Control"); got != "public, max-age=5" {
		t.Fatalf("generic fallback=%q", got)
	}
	req = httptest.NewRequest(http.MethodGet, "https://a.example/", nil)
	resp = &http.Response{StatusCode: http.StatusOK, Header: http.Header{
		http.CanonicalHeaderKey("VeloFlux-CDN-Cache-Control"):   []string{"public, max-age=7"},
		http.CanonicalHeaderKey("Cloudflare-CDN-Cache-Control"): []string{"public, max-age=9"},
	}}
	applyVercelCDNPolicy(resp, req)
	if got := resp.Header.Get("Vercel-CDN-Cache-Control"); got != "public, max-age=7" {
		t.Fatalf("veloflux priority=%q", got)
	}
	// HEAD is cacheable; empty host produces no cache tag.
	req = httptest.NewRequest(http.MethodHead, "https://a.example/", nil)
	req.Host = ""
	resp = &http.Response{StatusCode: http.StatusOK, Header: http.Header{http.CanonicalHeaderKey("CDN-Cache-Control"): []string{"public, max-age=3"}}}
	applyVercelCDNPolicy(resp, req)
	if got := resp.Header.Get("Vercel-CDN-Cache-Control"); got != "public, max-age=3" {
		t.Fatalf("HEAD policy=%q", got)
	}
	if got := resp.Header.Get("Vercel-Cache-Tag"); got != "" {
		t.Fatalf("empty host tag=%q", got)
	}
}

func TestCacheableForCDNAndPolicyHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "https://a.example/", nil)
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}
	if cdnPolicyFromHeaders(resp) != "" {
		t.Fatal("expected empty policy")
	}
	if !cacheableForCDN(resp, req) {
		t.Fatal("expected cacheable")
	}
	resp.Header.Set("Vercel-CDN-Cache-Control", "public, max-age=1")
	if cacheableForCDN(resp, req) {
		t.Fatal("explicit Vercel policy must block")
	}
}
