package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

func TestPublishSkillEntry(t *testing.T) {
	const header = "---\nname: publish-release\ndescription: \"Publish files\"\n---\n"
	for _, sep := range []string{"\n", "\r\n"} {
		raw := strings.ReplaceAll(header+"# Café\n", "\n", sep)
		entry, err := publishSkillEntry(raw)
		if err != nil || entry.Frontmatter["description"] != "Publish files" || len(entry.Resources) != 1 {
			t.Fatalf("line ending %q: %+v, %v", sep, entry, err)
		}
		file := entry.Resources[0]
		if file.Size != len(raw) || file.Digest != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(raw))) {
			t.Fatalf("manifest does not cover original %q bytes", sep)
		}
	}
	for _, bad := range []string{
		"",
		strings.Replace(header, "publish-release", "other", 1),
		strings.Replace(header, "Publish files", "", 1),
		strings.Replace(header, "\"Publish files\"", "null", 1),
		strings.TrimSuffix(header, "---\n"),
	} {
		if _, err := publishSkillEntry(bad); err == nil {
			t.Errorf("accepted invalid header %q", bad)
		}
	}
}

func TestMCPPublishSkill(t *testing.T) {
	f := testAPI(t)
	modern := func(method, name string, params map[string]any) *httptest.ResponseRecorder {
		return mcpPost20260728(t, f, method, name, params, true)
	}
	w := modern("server/discover", "", nil)
	var discover struct {
		Result struct {
			Capabilities struct {
				Extensions map[string]map[string]any `json:"extensions"`
			} `json:"capabilities"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &discover); err != nil || w.Code != 200 {
		t.Fatalf("discover: %d %s (%v)", w.Code, w.Body, err)
	}
	extensions := discover.Result.Capabilities.Extensions
	if extensions[skillsExtensionID] == nil || len(extensions[skillsExtensionID]) != 0 || extensions[uiExtensionID] == nil {
		t.Fatalf("wrong discover extensions: %+v", extensions)
	}

	readResult := func(w *httptest.ResponseRecorder) skillResult {
		t.Helper()
		var envelope struct {
			Result skillResult     `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		err := json.Unmarshal(w.Body.Bytes(), &envelope)
		r := envelope.Result
		if err != nil || w.Code != 200 || len(envelope.Error) != 0 || r.ResultType != "complete" ||
			r.CacheScope != "private" || !strings.Contains(w.Body.String(), `"ttlMs":0`) || w.Header().Get("Mcp-Session-Id") != "" {
			t.Fatalf("skill reply: %d %s (%v)", w.Code, w.Body, err)
		}
		return r
	}
	listed := readResult(modern("skills/list", "", nil))
	got := readResult(modern("skills/get", "", map[string]any{"uri": publishSkillURI}))
	if len(listed.Skills) != 1 || got.Skill == nil || !reflect.DeepEqual(listed.Skills[0], *got.Skill) {
		t.Fatalf("list and get disagree: %+v %+v", listed, got)
	}
	entry := got.Skill
	if entry.URI != publishSkillURI || entry.Frontmatter["name"] != publishSkillName ||
		len(entry.Frontmatter) != 2 || len(entry.Resources) != 1 {
		t.Fatalf("invalid entry: %+v", entry)
	}

	w = modern("resources/read", publishSkillURI, map[string]any{"uri": publishSkillURI})
	var resource struct {
		Result struct {
			Contents []struct {
				URI      string `json:"uri"`
				MIMEType string `json:"mimeType"`
				Text     string `json:"text"`
			} `json:"contents"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resource); err != nil || w.Code != 200 || len(resource.Result.Contents) != 1 {
		t.Fatalf("resources/read: %d %s (%v)", w.Code, w.Body, err)
	}
	content := resource.Result.Contents[0]
	if content.URI != publishSkillURI || content.MIMEType != "text/markdown" || content.Text != publishSkillMarkdown ||
		entry.Resources[0] != (skillFile{
			URI: content.URI, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content.Text))), Size: len(content.Text),
		}) {
		t.Fatal("manifest does not match the Markdown resource")
	}
	description, err := json.Marshal(entry.Frontmatter["description"])
	if err != nil || !strings.HasPrefix(strings.ReplaceAll(content.Text, "\r\n", "\n"), "---\nname: publish-release\ndescription: "+string(description)+"\n---\n") {
		t.Fatal("manifest frontmatter does not match the Markdown resource")
	}
}

func TestMCPSkillFallbackAndRefusals(t *testing.T) {
	f := testAPI(t)
	legacy := mcpPost(t, f, "initialize", map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "legacy", "version": "1"},
	})
	if legacy.Code != 200 || strings.Contains(legacy.Body.String(), skillsExtensionID) ||
		!strings.Contains(legacy.Body.String(), "use the publishing tools directly") {
		t.Fatalf("legacy initialize: %d %s", legacy.Code, legacy.Body)
	}
	refused := func(w *httptest.ResponseRecorder, code int64, message string) {
		t.Helper()
		var envelope struct {
			Error struct {
				Code    int64        `json:"code"`
				Message string       `json:"message"`
				Data    apiErrorBody `json:"data"`
			} `json:"error"`
			Result json.RawMessage `json:"result"`
		}
		err := json.Unmarshal(w.Body.Bytes(), &envelope)
		if err != nil || envelope.Error.Code != code || envelope.Error.Message != message ||
			envelope.Error.Data.Hint == "" || len(envelope.Result) != 0 {
			t.Fatalf("wrong refusal: %d %s (%v)", w.Code, w.Body, err)
		}
	}
	for _, method := range []string{"skills/list", "skills/get"} {
		w := mcpPost(t, f, method, map[string]any{})
		var reply struct {
			Error  *jsonrpc.Error
			Result json.RawMessage
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != 200 || reply.Error == nil || reply.Error.Code != jsonrpc.CodeMethodNotFound || !strings.Contains(reply.Error.Message, method) || len(reply.Result) != 0 {
			t.Fatalf("legacy %s: %d %s (%v)", method, w.Code, w.Body, err)
		}
	}
	refused(mcpPost20260728(t, f, "skills/get", "", map[string]any{"uri": "skill://other/SKILL.md"}, true),
		jsonrpc.CodeInvalidParams, "skill not found")
	refused(mcpPost20260728(t, f, "skills/list", "", map[string]any{"cursor": "unknown"}, true),
		jsonrpc.CodeInvalidParams, "invalid skills cursor")

	f.key = "invalid"
	for _, req := range []struct {
		method, name string
		params       map[string]any
	}{
		{"skills/list", "", nil},
		{"skills/get", "", map[string]any{"uri": publishSkillURI}},
		{"resources/read", publishSkillURI, map[string]any{"uri": publishSkillURI}},
	} {
		if w := mcpPost20260728(t, f, req.method, req.name, req.params, true); w.Code != 401 {
			t.Errorf("%s without a valid key: %d", req.method, w.Code)
		}
	}
}

// The skill covers what an agent cannot see in a tool result: how releases are
// served, what an update replaces and how visitors sign in.
func TestPublishSkillCoversSitesAndUpdates(t *testing.T) {
	for _, want := range []string{"index.html", "/TOKEN/", "`spa`", "`download_release`", "`updated_at`",
		"`set_password`", "`set_expiry`", "`expires_in_days`", "`default_after_expiry`", "`viewer`", "`notice`"} {
		if !strings.Contains(publishSkillMarkdown, want) {
			t.Errorf("the skill does not mention %s", want)
		}
	}
	// Each of these was once wrong or missing, and led to deleted files, a duplicate or a refused publish.
	reference, err := os.ReadFile("docs/MCP.md")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		text string
		want []string
	}{
		"skill": {publishSkillMarkdown, []string{
			"existing one keeps its own choice when you update it or call `set_expiry`: check it with `release_info` first",
			"If the user only wants the link to end, pass `\"after_expiry\": \"keep\"`",
			"Note `updated_at` from `release_info` first",
			"with the value it had before the update; do not compare it with your own clock",
			"Missing or unchanged: the content has not been replaced. If the first attempt may still be running, wait and look again",
			"A new `password` may be active all the same, so tell the user, and change it only if they ask",
			"You do not know the old value: check the content",
			fmt.Sprintf("can go on publishing for up to %d minutes, even if the client is gone", int(uploadPublishWindow.Minutes())),
			"wait and retry with the same key",
			"`FILE` replaced by the quoted path",
			"refused for a single file, also with `filename`",
			"with `index.html` at the top level: it is refused",
			"Routes with a dot, such as `/users/j.doe`, still answer 404",
			"pass its name as `filename` to `begin_upload`",
			"tick **Publish as one file** in the panel",
			"Within those 24 hours, always try that first",
			"`\"truncated\": true` leaves out older releases",
			"If you do not know the token, ask the user or the server owner before publishing again",
			"`\"incomplete\": true`, a release that neither shows may still exist: ask the server owner",
		}},
		"hint": {hintCheckReleases, []string{
			"with the value it had before the update, not with your own clock",
			"missing or unchanged, the content has not been replaced, but a new password may already be active",
			"\"truncated\": true leaves out older releases",
			"if you do not know the token, ask the server owner before publishing again",
			"\"incomplete\": true, a release that neither shows may still exist: ask the server owner",
		}},
		"hint for a running upload": {errorHints["another upload is in progress; call begin_upload again later"], []string{
			fmt.Sprintf("up to %d minutes after the last byte", int(uploadPublishWindow.Minutes()))}},
		"hint for a used ticket":     {errorHints["a valid, unused upload ticket from begin_upload is required"], []string{"replace FILE with the quoted path"}},
		"hint for a missing release": {errorHints["release not found"], []string{"Call release_info with the token"}},
		"docs/MCP.md": {string(reference), []string{
			fmt.Sprintf("can go on publishing for up to %d minutes, even if the client disconnects", int(uploadPublishWindow.Minutes())),
			"with the value it had before the update, not with the client's clock",
			"missing or unchanged, the content has not been replaced. A new password is stored before the new content is selected, so it may already be active",
			"A list with `truncated` leaves out older releases",
			"if you do not know the token, ask the server owner before publishing again",
			"If it answers `release not found` too, publish again without `token`",
			"First call `release_info` with the token",
			"replace it with the quoted local path",
		}},
	} {
		text := strings.Join(strings.Fields(c.text), " ")
		for _, want := range c.want {
			if !strings.Contains(text, want) {
				t.Errorf("the %s does not say: %s", name, want)
			}
		}
	}
}
