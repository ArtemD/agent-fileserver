package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUploadHintsNameEveryArgument(t *testing.T) {
	for _, msg := range []string{"invalid begin_upload arguments", "invalid upload request"} {
		for _, arg := range []string{"size", "sha256", "idempotency_key", "filename", "label", "password", "spa", "token", "expires_in_days", "after_expiry"} {
			if !strings.Contains(errorHints[msg], arg) {
				t.Errorf("%q hint omits %s", msg, arg)
			}
		}
	}
	// This one can also arrive after a ticket was used.
	if !strings.Contains(errorHints["could not maintain private API state"], "call begin_upload again") {
		t.Error("the hint does not say that a ticket upload needs a new ticket")
	}
	if !strings.Contains(hintPassword, "update keeps its current access") {
		t.Error("password hint does not cover updates:", hintPassword)
	}
}

// brokenContext makes staging fail with err, whatever err is.
type brokenContext struct {
	context.Context
	err error
}

func (c brokenContext) Err() error { return c.err }

func TestPublishFilesStagingCauses(t *testing.T) {
	f := testAPI(t)
	publish := func(ctx context.Context, content string) apiErrorBody {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"idempotency_key": requestID(), "files": []map[string]any{{"path": "a.bin", "content_base64": content}}})
		if err != nil {
			t.Fatal(err)
		}
		result := f.a.mcpPublish(ctx, httptest.NewRequest("POST", "/mcp", nil), "publish_files", raw)
		b, err := json.Marshal(result.Content[0])
		if err != nil {
			t.Fatal(err)
		}
		var text struct{ Text string }
		if err = json.Unmarshal(b, &text); err != nil || !result.IsError {
			t.Fatalf("result %s: %v", b, err)
		}
		return decodeErrorBody(t, []byte(text.Text))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := publish(ctx, "aGk="); got.Error != "request cancelled or timed out" {
		t.Errorf("cancelled: %+v", got)
	}
	if got := publish(brokenContext{context.Background(), errors.New("disk failed")}, "aGk="); got.Error != "could not stage files" || got.Reason != "" {
		t.Errorf("staging failure: %+v", got)
	}
	// Padding at the end of a decoder block, with more data after it, decodes
	// short without an error from the decoder itself.
	early := base64.StdEncoding.EncodeToString(make([]byte, 767)) + "AAAA"
	for _, bad := range []string{"!!!!", "AB=C", early} {
		if got := publish(context.Background(), bad); got.Error != "invalid files" || got.Entry != "a.bin" || !strings.Contains(got.Reason, "base64") {
			t.Errorf("bad base64 of %d bytes: %+v", len(bad), got)
		}
	}
	requireEmpty(t, f.a.incoming)
}
