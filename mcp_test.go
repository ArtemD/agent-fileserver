package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func mcpPost(t *testing.T, f apiFixture, method string, params any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/mcp", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+f.key)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", "2025-06-18")
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	return w
}

func mcpTool(t *testing.T, f apiFixture, name string, args any, failed bool) json.RawMessage {
	t.Helper()
	w := mcpPost(t, f, "tools/call", map[string]any{"name": name, "arguments": args})
	if w.Code != 200 {
		t.Fatalf("MCP status %d: %.2000s", w.Code, w.Body)
	}
	var result struct {
		Error  json.RawMessage `json:"error"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Error) > 0 || len(result.Result.Content) != 1 || result.Result.IsError != failed {
		t.Fatalf("unexpected MCP result: %.2000s (%v)", w.Body, err)
	}
	return json.RawMessage(result.Result.Content[0].Text)
}

func mcpPublishFile(t *testing.T, f apiFixture, args map[string]any) releaseView {
	t.Helper()
	raw := mcpTool(t, f, "publish_files", args, false)
	var v releaseView
	if err := json.Unmarshal(raw, &v); err != nil || !validToken(v.Token) {
		t.Fatalf("invalid release %s (%v)", raw, err)
	}
	return v
}

func TestMCPInitializeDiscoveryAndAnnotations(t *testing.T) {
	f := testAPI(t)
	w := mcpPost(t, f, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "integration", "version": "1"}})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"serverInfo"`) || w.Header().Get("Mcp-Session-Id") != "" {
		t.Fatalf("initialize: %d %s", w.Code, w.Body)
	}
	w = mcpPost(t, f, "tools/list", map[string]any{})
	var list struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
				Annotations struct {
					ReadOnly    bool `json:"readOnlyHint"`
					Destructive bool `json:"destructiveHint"`
					OpenWorld   bool `json:"openWorldHint"`
				} `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != 200 || len(list.Result.Tools) != 22 {
		t.Fatalf("tools: %d %s (%v)", w.Code, w.Body, err)
	}
	for _, tool := range list.Result.Tools {
		wantOpenWorld := tool.Name == "publish_files" || tool.Name == "publish_archive" || tool.Name == "remove_password" || tool.Name == "begin_upload" ||
			tool.Name == "set_front_page" || tool.Name == "set_favicon" || tool.Name == "reply_comment"
		if tool.Annotations.OpenWorld != wantOpenWorld || tool.InputSchema["additionalProperties"] != false {
			t.Fatalf("unsafe schema/annotation: %+v", tool)
		}
		if (tool.Name == "download_release" || tool.Name == "list_visits") && !tool.Annotations.ReadOnly || tool.Name == "remove_password" && !tool.Annotations.Destructive {
			t.Fatalf("incorrect annotation: %+v", tool)
		}
		if strings.Contains(string(mustJSON(t, tool.InputSchema)), "bearer") {
			t.Fatal("bearer argument exposed")
		}
	}
	raw := mcpTool(t, f, "server_info", map[string]any{}, false)
	if !bytes.Contains(raw, []byte(`"namespace":"default"`)) || bytes.Contains(raw, []byte(f.key)) {
		t.Fatalf("server_info: %s", raw)
	}
	var info struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &info); err != nil || info.Version == "" || info.Version != buildVersion {
		t.Fatalf("server_info version %q, want %q (err %v): %s", info.Version, buildVersion, err, raw)
	}
}

// mcpPost20260728 sends one sessionless MCP 2026-07-28 request: no initialize,
// the version and client capabilities in params._meta, and the Mcp-Method and
// Mcp-Name headers that such clients send.
func mcpPost20260728(t *testing.T, f apiFixture, method, name string, params map[string]any, withMeta bool) *httptest.ResponseRecorder {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	if withMeta {
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{uiExtensionID: map[string]any{"mimeTypes": []string{uiMIMEType}}}},
			"io.modelcontextprotocol/clientInfo":         map[string]string{"name": "integration", "version": "1"}}
	}
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/mcp", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+f.key)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", "2026-07-28")
	r.Header.Set("Mcp-Method", method)
	if name != "" {
		r.Header.Set("Mcp-Name", name)
	}
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	return w
}

func TestMCPDiscoveryIsolation(t *testing.T) {
	f := testAPI(t)
	// Share one server across legacy handshakes and modern discovery calls.
	// Run legacy initialization again after all concurrent requests finish.
	legacy := func(t *testing.T, version string) {
		w := mcpPost(t, f, "initialize", map[string]any{"protocolVersion": version, "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "fixture", "version": "1"}})
		var reply struct {
			Result struct {
				ProtocolVersion string
				Capabilities    struct{ Extensions map[string]json.RawMessage }
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != 200 || reply.Result.ProtocolVersion != version || w.Header().Get("Mcp-Session-Id") != "" {
			t.Fatalf("legacy %s: %d (%v)", version, w.Code, err)
		}
		extensions := reply.Result.Capabilities.Extensions
		if extensions[skillsExtensionID] != nil || extensions[uiExtensionID] == nil {
			t.Errorf("unexpected legacy extensions: %v", extensions)
		}
	}
	versions := []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}
	t.Run("concurrent", func(t *testing.T) {
		for _, v := range versions {
			t.Run(v, func(t *testing.T) { t.Parallel(); legacy(t, v) })
			t.Run("discover", func(t *testing.T) {
				t.Parallel()
				w := mcpPost20260728(t, f, "server/discover", "", nil, true)
				if w.Code != 200 || !strings.Contains(w.Body.String(), skillsExtensionID) {
					t.Fatalf("modern discovery lost Skills: %d", w.Code)
				}
			})
		}
	})
	legacy(t, "2025-06-18")
}

func TestMCPToolIntegerArguments(t *testing.T) {
	f := testAPI(t)
	// Server.AddTool delivers raw JSON to mcpDecode, not the SDK's typed adapter.
	for _, n := range []string{"30", "30.0", "3e1", "30.5", "3651"} {
		mcpTool(t, f, "upload_from_computer", map[string]any{"expires_in_days": json.RawMessage(n)}, n != "30")
	}
}

func TestMCPSessionless20260728(t *testing.T) {
	f := testAPI(t)
	var discover struct {
		Result struct {
			ResultType        string   `json:"resultType"`
			SupportedVersions []string `json:"supportedVersions"`
			Capabilities      struct {
				Tools      map[string]any            `json:"tools"`
				Resources  map[string]any            `json:"resources"`
				Extensions map[string]map[string]any `json:"extensions"`
			} `json:"capabilities"`
		} `json:"result"`
	}
	w := mcpPost20260728(t, f, "server/discover", "", nil, true)
	if err := json.Unmarshal(w.Body.Bytes(), &discover); err != nil || w.Code != 200 || discover.Result.ResultType != "complete" ||
		!slices.Contains(discover.Result.SupportedVersions, "2026-07-28") || !slices.Contains(discover.Result.SupportedVersions, "2025-06-18") ||
		discover.Result.Capabilities.Tools == nil || discover.Result.Capabilities.Resources == nil ||
		discover.Result.Capabilities.Extensions[uiExtensionID] == nil || w.Header().Get("Mcp-Session-Id") != "" {
		t.Fatalf("discover: %d %s (%v)", w.Code, w.Body, err)
	}
	// Older clients negotiate the same extension through initialize.
	w = mcpPost(t, f, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "integration", "version": "1"}})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"extensions":{"`+uiExtensionID+`":{}}`) {
		t.Fatalf("initialize extensions: %d %s", w.Code, w.Body)
	}

	var list struct {
		Result struct {
			ResultType string `json:"resultType"`
			Tools      []struct {
				Name string         `json:"name"`
				Meta map[string]any `json:"_meta"`
			} `json:"tools"`
		} `json:"result"`
	}
	w = mcpPost20260728(t, f, "tools/list", "", nil, true)
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != 200 || list.Result.ResultType != "complete" || len(list.Result.Tools) != 22 {
		t.Fatalf("tools/list: %d %s (%v)", w.Code, w.Body, err)
	}
	linked := 0
	for _, tool := range list.Result.Tools {
		if ui, ok := tool.Meta["ui"].(map[string]any); ok && strings.HasPrefix(fmt.Sprint(ui["resourceUri"]), "ui://agent-fileserver/") {
			linked++
		}
	}
	if linked == 0 {
		t.Fatalf("no tool links a panel under 2026-07-28: %s", w.Body)
	}

	var call struct {
		Error  json.RawMessage `json:"error"`
		Result struct {
			ResultType string `json:"resultType"`
			IsError    bool   `json:"isError"`
			Content    []struct {
				Text string `json:"text"`
			} `json:"content"`
			Meta map[string]map[string]any `json:"_meta"`
		} `json:"result"`
	}
	w = mcpPost20260728(t, f, "tools/call", "server_info", map[string]any{"name": "server_info", "arguments": map[string]any{}}, true)
	if err := json.Unmarshal(w.Body.Bytes(), &call); err != nil || w.Code != 200 || len(call.Error) > 0 || call.Result.ResultType != "complete" || call.Result.IsError ||
		len(call.Result.Content) != 1 || !strings.Contains(call.Result.Content[0].Text, `"namespace":"default"`) || strings.Contains(w.Body.String(), f.key) ||
		call.Result.Meta["io.modelcontextprotocol/serverInfo"]["name"] != "agent-fileserver" || w.Header().Get("Mcp-Session-Id") != "" {
		t.Fatalf("sessionless tools/call: %d %s (%v)", w.Code, w.Body, err)
	}

	// A 2026-07-28 request must carry its version in _meta, and the removed
	// handshake is refused rather than half-supported. Neither runs a tool.
	for _, c := range []struct{ method, name string }{{"tools/call", "server_info"}, {"initialize", ""}} {
		params := map[string]any{"name": "server_info", "arguments": map[string]any{}}
		if c.method == "initialize" {
			params = map[string]any{"protocolVersion": "2026-07-28", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "integration", "version": "1"}}
		}
		w = mcpPost20260728(t, f, c.method, c.name, params, false)
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"error"`) || strings.Contains(w.Body.String(), `"result"`) {
			t.Fatalf("%s without _meta version: %d %s", c.method, w.Code, w.Body)
		}
	}
	// A required tool name must match the body, even for read-only calls.
	for _, name := range []string{"", "list_releases"} {
		w = mcpPost20260728(t, f, "tools/call", name, map[string]any{"name": "server_info", "arguments": map[string]any{}}, true)
		var refused struct {
			Error  struct{ Code int }
			Result json.RawMessage
		}
		if err := json.Unmarshal(w.Body.Bytes(), &refused); err != nil || w.Code != 400 || refused.Error.Code != mcp.CodeHeaderMismatch || len(refused.Result) != 0 {
			t.Fatalf("wrong Mcp-Name refusal: %d (%v)", w.Code, err)
		}
	}
	// Unauthenticated sessionless calls are refused like any other.
	f.key = "invalid"
	if w = mcpPost20260728(t, f, "tools/call", "server_info", map[string]any{"name": "server_info", "arguments": map[string]any{}}, true); w.Code != 401 {
		t.Fatalf("sessionless call without a valid key: %d %s", w.Code, w.Body)
	}
}

type mcpTestTransport func(*http.Request) (*http.Response, error)

func (f mcpTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMCPOfficialSDKClientAndRevocation(t *testing.T) {
	f := testAPI(t)
	server := httptest.NewServer(f.a)
	defer server.Close()
	clientHTTP := &http.Client{Transport: mcpTestTransport(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+f.key)
		return http.DefaultTransport.RoundTrip(r)
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "SDK integration", Version: "test"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp", HTTPClient: clientHTTP, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 22 {
		t.Fatalf("SDK ListTools: %v", err)
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "server_info", Arguments: map[string]any{}})
	if err != nil || result.IsError || len(result.Content) != 1 {
		t.Fatalf("SDK CallTool: %v", err)
	}
	if err = f.tokens.Revoke("test agent"); err != nil {
		t.Fatal(err)
	}
	if _, err = session.ListTools(ctx, nil); err == nil {
		t.Fatal("revoked credential still usable with SDK client")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMCPSharedManagementAndIdempotency(t *testing.T) {
	f := testAPI(t)
	args := map[string]any{"label": "text document", "password": "visitor-password", "idempotency_key": requestID(), "files": []map[string]any{{"path": "hello.txt", "text": "hello world"}}}
	v := mcpPublishFile(t, f, args)
	if !v.Protected || v.OriginalFilename != "hello.txt" || !strings.HasPrefix(v.URL, f.a.s.baseURL+"/") {
		t.Fatalf("release: %+v", v)
	}
	replay := mcpPublishFile(t, f, args)
	if replay.Token != v.Token {
		t.Fatal("idempotency not shared")
	}
	args["label"] = "changed"
	mcpTool(t, f, "publish_files", args, true)
	base := map[string]any{"token": v.Token}
	mcpTool(t, f, "release_info", base, false)
	mcpTool(t, f, "list_releases", map[string]any{}, false)
	download := mcpTool(t, f, "download_release", base, false)
	var d struct {
		Inline bool   `json:"inline"`
		Data   string `json:"content_base64"`
	}
	if json.Unmarshal(download, &d) != nil || !d.Inline || d.Data != base64.StdEncoding.EncodeToString([]byte("hello world")) {
		t.Fatalf("download: %s", download)
	}
	mcpTool(t, f, "set_password", map[string]any{"token": v.Token, "password": "replacement-password"}, false)
	p, _ := f.a.s.policy(v.Token)
	if !p.Check("viewer", "replacement-password") {
		t.Fatal("MCP did not update REST policy")
	}
	reset := mcpTool(t, f, "reset_password", base, false)
	var resetResult struct {
		Password string `json:"password"`
	}
	_ = json.Unmarshal(reset, &resetResult)
	p, _ = f.a.s.policy(v.Token)
	if len(resetResult.Password) < 24 || !p.Check("viewer", resetResult.Password) {
		t.Fatal("reset password not usable")
	}
	mcpTool(t, f, "remove_password", base, false)
	p, _ = f.a.s.policy(v.Token)
	if p.Protected {
		t.Fatal("password not removed")
	}
	mcpTool(t, f, "delete_release", base, false)
	if _, err := f.a.s.info(v.Token); err == nil {
		t.Fatal("delete not shared")
	}
	mcpTool(t, f, "release_info", base, true)
}

func TestMCPPublishFilesArchiveAndZIP(t *testing.T) {
	f := testAPI(t)
	v := mcpPublishFile(t, f, map[string]any{"spa": true, "idempotency_key": requestID(), "files": []map[string]any{
		{"path": "index.html", "text": "<h1>hello</h1>"}, {"path": "assets/logo.svg", "content_base64": base64.StdEncoding.EncodeToString([]byte("<svg/>"))}}})
	if !v.SPA || v.Files != 2 || v.OriginalFilename != "" {
		t.Fatalf("%+v", v)
	}
	var z bytes.Buffer
	zw := zip.NewWriter(&z)
	file, _ := zw.Create("wrapped/index.html")
	_, _ = io.WriteString(file, "<h1>ZIP</h1>")
	_ = zw.Close()
	for _, archive := range [][]byte{
		fixtureTar(t, tarFixture{"bundle/index.html", 0, "<h1>tar</h1>", nil}),
		fixtureGzip(t, fixtureTar(t, tarFixture{"bundle/index.html", 0, "<h1>gzip</h1>", nil})),
		z.Bytes(),
	} {
		result := mcpTool(t, f, "publish_archive", map[string]any{"archive_base64": base64.StdEncoding.EncodeToString(archive), "idempotency_key": requestID()}, false)
		var release releaseView
		if json.Unmarshal(result, &release) != nil || !validToken(release.Token) {
			t.Fatalf("invalid archive publish: %s", result)
		}
	}
}

type mcpUnreadBody struct{ reads int }

func (b *mcpUnreadBody) Read([]byte) (int, error) { b.reads++; return 0, io.EOF }
func (b *mcpUnreadBody) Close() error             { return nil }

func TestMCPAuthenticationOriginAdmissionAndBodyLimits(t *testing.T) {
	f := testAPI(t)
	for _, tc := range []struct {
		key, origin, method, target string
		length                      int64
		status                      int
		busy                        bool
	}{
		{"wrong", "", "POST", "/mcp", -1, 401, false},
		{f.key, "https://evil.invalid", "POST", "/mcp", -1, 403, false},
		{f.key, "null", "POST", "/mcp", -1, 403, false},
		{f.key, "", "GET", "/mcp", -1, 405, false},
		{f.key, "", "DELETE", "/mcp", -1, 405, false},
		{f.key, "", "POST", "/mcp", -1, 429, true},
		{f.key, "", "POST", "/mcp", f.a.mcpBodyLimit() + 1, 413, false},
		{f.key, "", "POST", "/mcp?key=bad", -1, 404, false},
	} {
		body := new(mcpUnreadBody)
		r := httptest.NewRequest(tc.method, tc.target, nil)
		r.Body, r.ContentLength = body, tc.length
		r.Header.Set("Authorization", "Bearer "+tc.key)
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if tc.busy {
			f.a.mcpAdmission <- struct{}{}
		}
		w := httptest.NewRecorder()
		f.a.ServeHTTP(w, r)
		if tc.busy {
			<-f.a.mcpAdmission
		}
		if w.Code != tc.status || body.reads != 0 || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%+v: status=%d reads=%d body=%s", tc, w.Code, body.reads, w.Body)
		}
	}
	// Exact configured public origin is accepted (never wildcard or prefix).
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	r.Header.Set("Authorization", "Bearer "+f.key)
	public, _ := url.Parse(f.a.s.baseURL)
	r.Header.Set("Origin", public.Scheme+"://"+public.Host)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("same origin: %d %s", w.Code, w.Body)
	}
	if err := f.tokens.Revoke("test agent"); err != nil {
		t.Fatal(err)
	}
	w = mcpPost(t, f, "tools/list", map[string]any{})
	if w.Code != 401 {
		t.Fatalf("revocation: %d %s", w.Code, w.Body)
	}
}

func TestMCPRejectsUnsafeAndUnboundedArguments(t *testing.T) {
	f := testAPI(t)
	for _, args := range []map[string]any{
		{"files": []map[string]any{{"path": "ok.txt", "text": "ok"}}},
		{"idempotency_key": requestID(), "files": []map[string]any{{"path": "../escape.txt", "text": "bad"}}},
		{"idempotency_key": requestID(), "files": []map[string]any{{"path": ".env", "text": "bad"}}},
		{"idempotency_key": requestID(), "files": []map[string]any{{"path": "ok.txt", "text": "x", "content_base64": "eA=="}}},
		{"idempotency_key": requestID(), "files": []map[string]any{{"path": "ok.txt", "content_base64": "%%%="}}},
		{"idempotency_key": requestID(), "files": []map[string]any{{"path": "ok.txt", "text": "x"}}, "bearer": "never-accepted"},
	} {
		mcpTool(t, f, "publish_files", args, true)
	}
	mcpTool(t, f, "publish_archive", map[string]any{"idempotency_key": requestID(), "archive_base64": base64.StdEncoding.EncodeToString(make([]byte, f.a.cfg.MaxUploadBytes+1))}, true)
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(`[{"jsonrpc":"2.0","id":1,"method":"tools/list"}]`))
	r.Header.Set("Authorization", "Bearer "+f.key)
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatal("batch accepted")
	}
	// Exercise chunked/unknown-length body cap, not only Content-Length.
	r = httptest.NewRequest("POST", "/mcp", io.MultiReader(strings.NewReader("{"), io.LimitReader(zeroReader{}, f.a.mcpBodyLimit()+1)))
	r.Header.Set("Authorization", "Bearer "+f.key)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w = httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	if w.Code != 413 {
		t.Fatalf("streamed limit: %d %.500s", w.Code, w.Body)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestMCPDownloadLargeRefusedAndCaptureBound(t *testing.T) {
	f := testAPI(t)
	f.a.cfg.MaxExtractBytes = 2 << 20
	v := publishAPI(t, f, `{}`, tarFixture{"large.pdf", 0, strings.Repeat("x", mcpInlineBytes+1), nil})
	raw := string(mcpTool(t, f, "download_release", map[string]any{"token": v.Token}, true))
	if !strings.Contains(raw, "1 MiB") || strings.Contains(raw, "download_url") || strings.Contains(raw, "/_api/") || strings.Contains(raw, f.key) {
		t.Fatalf("large download must be refused without any HTTP fallback: %s", raw)
	}
	w := &mcpCapture{header: make(http.Header), limit: 8}
	if _, err := w.Write([]byte("123456789")); err == nil || !w.overflow || w.body.Len() > 8 {
		t.Fatal("capture retained excess output")
	}
}

func TestMCPConcurrentAdmissionBeforeRead(t *testing.T) {
	f := testAPI(t)
	// Fill both admission pools: the single large slot and every small slot.
	f.a.mcpAdmission <- struct{}{}
	defer func() { <-f.a.mcpAdmission }()
	for range mcpSmallSlots {
		f.a.mcpSmallAdmission <- struct{}{}
		defer func() { <-f.a.mcpSmallAdmission }()
	}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			body := new(mcpUnreadBody)
			r := httptest.NewRequest("POST", "/mcp", nil)
			r.Header.Set("Authorization", "Bearer "+f.key)
			r.Body = body
			if i%2 == 0 {
				r.ContentLength = mcpSmallBodyBytes + 1 // large pool
			}
			w := httptest.NewRecorder()
			f.a.ServeHTTP(w, r)
			if w.Code != 429 || body.reads > 0 {
				t.Errorf("concurrent admission status=%d reads=%d", w.Code, body.reads)
			}
		})
	}
	wg.Wait()
}

func TestMCPRejectsDuplicateAliasedAndNestedArguments(t *testing.T) {
	for _, raw := range []string{
		`{"idempotency_key":"aaaaaaaaaaaaaaaa","idempotency_key":"bbbbbbbbbbbbbbbb"}`,
		`{"IDEMPOTENCY_KEY":"aaaaaaaaaaaaaaaa"}`,
		`{"idempotency_key":"aaaaaaaaaaaaaaaa","files":[{"path":"a.txt","path":"b.txt","text":"x"}]}`,
		`{"idempotency_key":"aaaaaaaaaaaaaaaa","files":[{"path":"a.txt","text":{"secret":"x"}}]}`,
		`{"idempotency_key":"aaaaaaaaaaaaaaaa","files":[{"path":"a.txt","TEXT":"x"}]}`,
		`null`,
		`{} {}`,
	} {
		var args mcpPublishArgs
		if err := mcpDecode(json.RawMessage(raw), &args); err == nil {
			t.Fatalf("accepted invalid input: %s", raw)
		}
	}
	var args mcpPublishArgs
	raw := `{"idempotency_key":"aaaaaaaaaaaaaaaa","files":[{"path":"a.txt","text":"quotes: \" and slash: \\ and braces: {} []"}]}`
	if err := mcpDecode(json.RawMessage(raw), &args); err != nil || len(args.Files) != 1 || args.Files[0].Text == nil {
		t.Fatalf("valid escaped contents rejected: %v", err)
	}
}

func TestMCPArrayCardinalityBoundBeforeAllocation(t *testing.T) {
	for _, element := range []string{"{}", "null"} {
		raw := json.RawMessage(`{"files":[` + strings.Repeat(element+",", mcpMaxFiles) + element + `]}`)
		var args mcpPublishArgs
		err := mcpDecode(raw, &args)
		if err == nil || element == "{}" && !errors.Is(err, errMCPArrayLimit) || args.Files != nil {
			t.Fatalf("cardinality bound must precede Unmarshal (%s): %v", element, err)
		}
	}
	// A compact body can fit millions of empty elements under the envelope
	// byte cap. It must retain no slice and do only <=5000 elements' work.
	raw := json.RawMessage(`{"files":[` + strings.Repeat("{},", 999999) + `{}]}`)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var args mcpPublishArgs
	err := mcpDecode(raw, &args)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, errMCPArrayLimit) || args.Files != nil {
		t.Fatalf("million-element input reached Unmarshal: %v", err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 16<<20 {
		t.Fatalf("excess allocation before array rejection: %d", allocated)
	}
}

func TestMCPRejectsExplicitNullBeforePublicActivation(t *testing.T) {
	f := testAPI(t)
	archive := base64.StdEncoding.EncodeToString(fixtureTar(t, tarFixture{"hello.txt", 0, "fixture", nil}))
	for _, name := range []string{"publish_files", "publish_archive"} {
		for _, field := range []string{"password", "label", "spa"} {
			t.Run(name+"/"+field, func(t *testing.T) {
				args := map[string]any{"idempotency_key": requestID(), field: nil}
				if name == "publish_files" {
					args["files"] = []map[string]any{{"path": "hello.txt", "text": "fixture"}}
				} else {
					args["archive_base64"] = archive
				}
				mcpTool(t, f, name, args, true)
				active, err := f.a.s.list()
				if err != nil || len(active) != 0 {
					t.Fatal("invalid nullable argument activated a release")
				}
			})
		}
	}
	for _, file := range []map[string]any{
		{"path": nil, "text": "fixture"},
		{"path": "hello.txt", "text": nil, "content_base64": "Zml4dHVyZQ=="},
		{"path": "hello.txt", "text": "fixture", "content_base64": nil},
	} {
		mcpTool(t, f, "publish_files", map[string]any{
			"idempotency_key": requestID(), "files": []map[string]any{file},
		}, true)
	}
	active, err := f.a.s.list()
	if err != nil || len(active) != 0 {
		t.Fatal("invalid nullable file content activated a release")
	}
	// Omitting a password is still the explicitly documented public mode.
	v := mcpPublishFile(t, f, map[string]any{"idempotency_key": requestID(),
		"files": []map[string]any{{"path": "hello.txt", "text": "fixture"}}})
	if v.Protected {
		t.Fatal("omitted password no longer publishes in documented public mode")
	}
}

func TestMCPProtocolStructuralBudgetBeforeSDK(t *testing.T) {
	for _, raw := range []string{
		`{"params":{"_meta":{"items":[` + strings.Repeat("null,", mcpMaxFiles) + `null]}}}`,
		strings.Repeat("[", mcpMaxJSONDepth+1) + `0` + strings.Repeat("]", mcpMaxJSONDepth+1),
		`{` + strings.Repeat(`"x":null,`, mcpMaxJSONItems+1) + `"end":null}`,
	} {
		if _, err := io.ReadAll(&mcpJSONBudgetReader{r: strings.NewReader(raw)}); err == nil {
			t.Fatal("structurally oversized protocol input accepted")
		}
	}
	// Quoted delimiters/commas and escapes do not consume the structural budget.
	raw := string(mustJSON(t, map[string]string{"text": strings.Repeat(`{},[]\"`, mcpMaxJSONItems+1)}))
	if _, err := io.ReadAll(&mcpJSONBudgetReader{r: strings.NewReader(raw)}); err != nil {
		t.Fatalf("ordinary string content charged as structure: %v", err)
	}
	f := testAPI(t)
	metadata := make([]any, mcpMaxFiles+1)
	w := mcpPost(t, f, "tools/list", map[string]any{"_meta": map[string]any{"items": metadata}})
	if w.Code != 400 || !strings.Contains(w.Body.String(), "array entry limit") {
		t.Fatalf("SDK metadata was not rejected before decode: %d %.500s", w.Code, w.Body)
	}
}

func TestMCPAuditDoesNotContainArgumentsOrCredentials(t *testing.T) {
	f := testAPI(t)
	log, err := os.CreateTemp(t.TempDir(), "audit-")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	previous := os.Stderr
	os.Stderr = log
	defer func() { os.Stderr = previous }()
	mcpPublishFile(t, f, map[string]any{"label": "PRIVATE_LABEL_SENTINEL", "password": "PRIVATE_PASSWORD_SENTINEL", "idempotency_key": requestID(),
		"files": []map[string]any{{"path": "hello.txt", "text": "PRIVATE_CONTENT_SENTINEL"}}})
	if _, err = log.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{f.key, "PRIVATE_LABEL_SENTINEL", "PRIVATE_PASSWORD_SENTINEL", "PRIVATE_CONTENT_SENTINEL"} {
		if bytes.Contains(b, []byte(secret)) {
			t.Fatal("sensitive tool data appeared in audit")
		}
	}
	if !bytes.Contains(b, []byte(`"operation":"publish"`)) || !bytes.Contains(b, []byte(`"operation":"mcp"`)) {
		t.Fatal("shared API audits missing")
	}
}

func FuzzMCPDecode(f *testing.F) {
	for _, raw := range []string{`{}`, `{"files":[{"path":"a.txt","text":"hello"}],"idempotency_key":"aaaaaaaaaaaaaaaa"}`, `{"files":null}`, `{"files":[{},{}]}`} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		var args mcpPublishArgs
		_ = mcpDecode(json.RawMessage(raw), &args)
	})
}

// Opt-in integration probe for the documented 100 MiB server-side request.
// Run separately in a constrained worker/container; normal race tests stay small.
func TestMCPLargeArchive(t *testing.T) {
	if os.Getenv("FSERVER_TEST_LARGE_MCP") != "1" {
		t.Skip("set FSERVER_TEST_LARGE_MCP=1 for 100 MiB memory probe")
	}
	f := testAPI(t)
	f.a.cfg.MaxUploadBytes = mcpMaxArchiveBytes
	f.a.cfg.MaxExtractBytes = mcpMaxArchiveBytes
	handler, err := f.a.newMCPHandler()
	if err != nil {
		t.Fatal(err)
	}
	f.a.mcpHandler = handler
	// Exact 100 MiB tar: one regular file plus its 512-byte header and 1024-byte
	// trailer. This tests decoded size, not a tiny compressed stand-in.
	archive := fixtureTar(t, tarFixture{"large.pdf", 0, strings.Repeat("a", mcpMaxArchiveBytes-1536), nil})
	if len(archive) != mcpMaxArchiveBytes {
		t.Fatalf("probe archive size=%d", len(archive))
	}
	mcpTool(t, f, "publish_archive", map[string]any{"idempotency_key": requestID(), "archive_base64": base64.StdEncoding.EncodeToString(archive)}, false)
}

func TestManagementKeyHeaderAlternatives(t *testing.T) {
	f := testAPI(t)
	call := func(target string, headers map[string]string) int {
		var body *bytes.Reader
		method := "GET"
		if target == "/mcp" {
			method = "POST"
			body = bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		} else {
			body = bytes.NewReader(nil)
		}
		r := httptest.NewRequest(method, target, body)
		if target != "/mcp" {
			r = internal(r)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("MCP-Protocol-Version", "2025-06-18")
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		f.a.ServeHTTP(w, r)
		return w.Code
	}
	for _, tc := range []struct {
		name    string
		headers map[string]string
		status  int
	}{
		{"x-auth-token api", map[string]string{"X-Auth-Token": f.key}, 200},
		{"bearer api", map[string]string{"Authorization": "Bearer " + f.key}, 200},
		{"authorization wins over x-auth-token", map[string]string{"Authorization": "Basic Zm9vOmJhcg==", "X-Auth-Token": f.key}, 401},
		{"wrong x-auth-token", map[string]string{"X-Auth-Token": "wrong"}, 401},
		{"x-auth-token with space", map[string]string{"X-Auth-Token": "Bearer " + f.key}, 401},
	} {
		if got := call("/_api/v1/me", tc.headers); got != tc.status {
			t.Fatalf("%s: status %d, want %d", tc.name, got, tc.status)
		}
	}
	// MCP sub-requests must carry the same credential to the shared API.
	if got := call("/mcp", map[string]string{"X-Auth-Token": f.key}); got != 200 {
		t.Fatalf("MCP with X-Auth-Token: status %d", got)
	}
	r := httptest.NewRequest("POST", "/mcp", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_releases","arguments":{}}}`)))
	r.Header.Set("X-Auth-Token", f.key)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", "2025-06-18")
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	if w.Code != 200 || strings.Contains(w.Body.String(), `"isError":true`) {
		t.Fatalf("MCP tool call with X-Auth-Token failed: %d %.500s", w.Code, w.Body)
	}
}

// TestMCPDocumentation exports only public contracts, never fixture credentials,
// disk observations or a deployment's environment. testAPI uses smaller limits.
func TestMCPDocumentation(t *testing.T) {
	f := testAPIWithConfig(t, apiConfig{DefaultExpiryDays: defaultExpiryDays, DefaultComments: true})
	w := mcpPost(t, f, "tools/list", map[string]any{})
	var response struct {
		Result struct {
			Tools []struct {
				Name        string
				InputSchema json.RawMessage
			}
			NextCursor string
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Result.Tools) == 0 || response.Result.NextCursor != "" {
		t.Fatalf("expected a complete tools/list response (status %d): %v", w.Code, err)
	}
	var info struct {
		Limits map[string]int64
		Upload map[string]int64
		Expiry int    `json:"default_expiry_days"`
		After  string `json:"default_after_expiry"`
		// DefaultComments and Comments are what the docs say about comments.
		DefaultComments bool             `json:"default_comments"`
		Comments        map[string]int64 `json:"comments"`
		Visits          struct {
			Recording bool `json:"recording"`
			Country   struct {
				Source string `json:"source"`
			} `json:"country"`
		} `json:"visits"`
	}
	if err := json.Unmarshal(mcpTool(t, f, "server_info", map[string]any{}, false), &info); err != nil {
		t.Fatal(err)
	}
	// The shipped default never deletes anything.
	if info.Expiry != 90 || info.After != "keep" {
		t.Fatalf("default expiry %d and after_expiry %q", info.Expiry, info.After)
	}
	if dir := os.Getenv("FSERVER_TEST_DOCS_DIR"); dir != "" {
		out, err := os.OpenFile(dir+"/contract.json", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer out.Close()
		if err := json.NewEncoder(out).Encode(map[string]any{
			"tools": response.Result.Tools, "info": info, "download": mcpInlineBytes, "list": mcpListMax,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMCPSmallRequestsAdmittedConcurrently(t *testing.T) {
	f := testAPI(t)
	f.a.mcpAdmission <- struct{}{} // a large publish holds the single slot
	defer func() { <-f.a.mcpAdmission }()
	for i := 0; i < mcpSmallSlots; i++ {
		if w := mcpPost(t, f, "tools/list", map[string]any{}); w.Code != 200 {
			t.Fatalf("small request %d refused while the large slot is busy: %d", i, w.Code)
		}
	}
	// A large body still needs the single slot.
	body := new(mcpUnreadBody)
	r := httptest.NewRequest("POST", "/mcp", nil)
	r.Body, r.ContentLength = body, mcpSmallBodyBytes+1
	r.Header.Set("Authorization", "Bearer "+f.key)
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	if w.Code != 429 || body.reads != 0 {
		t.Fatalf("large request admitted past the busy slot: %d reads=%d", w.Code, body.reads)
	}
}
