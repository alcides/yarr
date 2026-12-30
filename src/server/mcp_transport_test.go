package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nkanaev/yarr/src/storage"
	"github.com/nkanaev/yarr/src/storage/model"
)

func TestMCPTransportGuards(t *testing.T) {
	cases := []struct {
		name, origin, contentType, authorization, version, method string
		status                                                    int
	}{
		{name: "valid", status: 200},
		{name: "same origin", origin: "http://example.com", status: 200},
		{name: "JSON charset", contentType: "application/json; charset=utf-8", status: 200},
		{name: "cross origin", origin: "https://other.example", status: 403},
		{name: "cross port", origin: "http://example.com:3000", status: 403},
		{name: "localhost is not a wildcard", origin: "http://localhost:3000", status: 403},
		{name: "opaque origin", origin: "null", status: 403},
		{name: "origin with path", origin: "http://example.com/path", status: 403},
		{name: "form body", contentType: "application/x-www-form-urlencoded", status: 415},
		{name: "text body", contentType: "text/plain", status: 415},
		{name: "missing media type", contentType: "missing", status: 415},
		{name: "bare credential", authorization: "bare", status: 401},
		{name: "wrong scheme", authorization: "Basic token", status: 401},
		{name: "wrong token", authorization: "Bearer wrong", status: 401},
		{name: "unknown protocol", version: "2099-01-01", status: 400},
		{name: "negotiated protocol", version: "2025-11-25", status: 200},
		{name: "GET without stream", method: "GET", status: 405},
		{name: "DELETE without session", method: "DELETE", status: 405},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := mcpTestServer(t)
			method := tc.method
			if method == "" {
				method = "POST"
			}
			req := httptest.NewRequest(method, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.Host = "example.com"
			contentType := tc.contentType
			if contentType == "" {
				contentType = "application/json"
			}
			if contentType != "missing" {
				req.Header.Set("Content-Type", contentType)
			}
			token := srv.Auth.FeverAPIKey(req)
			authorization := tc.authorization
			if authorization == "" {
				authorization = "Bearer " + token
			}
			if authorization == "bare" {
				authorization = token
			}
			req.Header.Set("Authorization", authorization)
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("MCP-Protocol-Version", tc.version)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("got %d: %s, want %d", rec.Code, rec.Body.String(), tc.status)
			}
			if tc.status == 405 && rec.Header().Get("Allow") != "POST" {
				t.Fatal("missing Allow header")
			}
		})
	}
}

func TestMCPRequiresConfiguredAuthentication(t *testing.T) {
	srv, _, _ := mcpTestServer(t)
	srv.Auth = nil
	rec := rpcCall(t, srv, "anything", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", rec.Code)
	}
}

func TestMCPRejectsOversizeBeforeMutation(t *testing.T) {
	srv, _, items := mcpTestServer(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"mark_all_read","arguments":{}}}` + strings.Repeat(" ", mcpMaxBody)
	rec := rpcCall(t, srv, srv.Auth.FeverAPIKey(nil), body)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d, want 413", rec.Code)
	}
	if srv.db(nil).GetItem(items[0].Id).Status != model.UNREAD {
		t.Fatal("oversized request changed an article")
	}
}

func TestMCPNotificationDoesNotExecuteTools(t *testing.T) {
	srv, _, items := mcpTestServer(t)
	body := `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"mark_all_read","arguments":{}}}`
	rec := rpcCall(t, srv, srv.Auth.FeverAPIKey(nil), body)
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Fatalf("invalid notification response: %d %s", rec.Code, rec.Body.String())
	}
	if srv.db(nil).GetItem(items[0].Id).Status != model.UNREAD {
		t.Fatal("notification executed a tool")
	}
}

func TestMCPInvalidArgumentsHaveNoSideEffects(t *testing.T) {
	for _, args := range []string{`null`, `[]`, `{"feed":1}`, `{"feed_id":null}`, `{"feed_id":"1"}`, `{"feed_id":-1}`, `{"folder_id":999999}`} {
		t.Run(args, func(t *testing.T) {
			srv, _, items := mcpTestServer(t)
			if _, isErr := callTextResult(t, srv, "mark_all_read", args); !isErr {
				t.Fatal("invalid filter accepted")
			}
			if srv.db(nil).GetItem(items[0].Id).Status != model.UNREAD {
				t.Fatal("invalid filter changed an article")
			}
		})
	}
}

func TestMCPInvalidIDsAndParseError(t *testing.T) {
	srv, _, _ := mcpTestServer(t)
	for _, id := range []string{"null", "true", "[]", "{}"} {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"ping"}`, id)
		resp := decode(t, rpcCall(t, srv, srv.Auth.FeverAPIKey(nil), body))
		if resp.Error == nil || resp.Error.Code != -32600 || string(resp.ID) != "null" {
			t.Fatalf("invalid id accepted: %+v", resp)
		}
	}
	for _, id := range []string{`"request-1"`, "9007199254740993"} {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"ping"}`, id)
		resp := decode(t, rpcCall(t, srv, srv.Auth.FeverAPIKey(nil), body))
		if resp.Error != nil || string(resp.ID) != id {
			t.Fatalf("id not preserved: %+v", resp)
		}
	}
	rec := rpcCall(t, srv, srv.Auth.FeverAPIKey(nil), `{`)
	var response map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if string(response["id"]) != "null" {
		t.Fatal("parse error must have a null id")
	}
}

func TestMCPBasePath(t *testing.T) {
	srv, _, _ := mcpTestServer(t)
	srv.BasePath = "/reader"
	rec := rpcCall(t, srv, srv.Auth.FeverAPIKey(nil), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if rec.Code != 200 || decode(t, rec).Error != nil {
		t.Fatalf("MCP with base path failed: %s", rec.Body.String())
	}
}

type mcpTrackingStorage struct {
	storage storage.Storage
	request *http.Request
}

func (p *mcpTrackingStorage) GetStorage(r *http.Request) storage.Storage {
	p.request = r
	return p.storage
}

func TestMCPUsesRequestStorage(t *testing.T) {
	srv, _, _ := mcpTestServer(t)
	provider := &mcpTrackingStorage{storage: srv.db(nil)}
	srv.Storage = provider
	if _, isErr := callTextResult(t, srv, "list_feeds", `{}`); isErr {
		t.Fatal("listing failed")
	}
	if provider.request == nil || provider.request.URL.Path != "/mcp" {
		t.Fatal("storage did not receive the MCP request")
	}
}

type mcpIngestor struct{ called bool }

func (i *mcpIngestor) AddFeed(ctx context.Context, db storage.Storage, link FeedLink) (AddFeedResult, error) {
	i.called = true
	return AddFeedResult{Feed: db.CreateFeed(model.CreateFeedParams{Title: "Subscribed", FeedLink: link.URL})}, nil
}
func (i *mcpIngestor) AddOPML(context.Context, storage.Storage, io.Reader) error { return nil }

func TestMCPSubscribeUsesUpstreamIngestor(t *testing.T) {
	srv, _, _ := mcpTestServer(t)
	ingestor := &mcpIngestor{}
	srv.Ingestor = ingestor
	folder := srv.db(nil).CreateFolder("Subscriptions")
	text, isErr := callTextResult(t, srv, "subscribe", fmt.Sprintf(`{"url":"https://news.example/feed","folder_id":%d}`, folder.Id))
	if isErr || !ingestor.called || !strings.Contains(text, "Subscribed") {
		t.Fatalf("subscribe failed: %s", text)
	}
	feeds := srv.db(nil).ListFeeds()
	found := false
	for _, feed := range feeds {
		if feed.FeedLink == "https://news.example/feed" {
			found = feed.FolderId != nil && *feed.FolderId == folder.Id
		}
	}
	if !found {
		t.Fatal("subscription was not assigned to its folder")
	}
}

func TestMCPSubscribeChoicesErrorsAndURLValidation(t *testing.T) {
	srv, _, _ := mcpTestServer(t)
	srv.Ingestor = fakeIngestor{result: AddFeedResult{Choices: []FeedLink{{URL: "https://example.com/atom", Title: "Atom"}}}}
	text, isErr := callTextResult(t, srv, "subscribe", `{"url":"https://example.com"}`)
	if isErr || !strings.Contains(text, "https://example.com/atom") {
		t.Fatalf("missing discovery choices: %s", text)
	}
	srv.Ingestor = fakeIngestor{err: errors.New("internal failure")}
	text, isErr = callTextResult(t, srv, "subscribe", `{"url":"https://example.com"}`)
	if !isErr || strings.Contains(text, "internal failure") {
		t.Fatalf("invalid error response: %s", text)
	}
	for _, url := range []string{"file:///etc/hosts", "/relative", "javascript:alert(1)"} {
		if _, isErr := callTextResult(t, srv, "subscribe", fmt.Sprintf(`{"url":%q}`, url)); !isErr {
			t.Fatalf("accepted URL %s", url)
		}
	}
}

func TestMCPArticlePaginationAndSearch(t *testing.T) {
	srv, _, items := mcpTestServer(t)
	text, isErr := callTextResult(t, srv, "list_articles", fmt.Sprintf(`{"after":%d,"limit":1,"newest_first":false}`, items[0].Id))
	if isErr || strings.Contains(text, "First post") || !strings.Contains(text, "Second post") || strings.Contains(text, "Third post") {
		t.Fatalf("invalid page: %s", text)
	}
	text, isErr = callTextResult(t, srv, "list_articles", `{"search":"world"}`)
	if isErr || !strings.Contains(text, "First post") || strings.Contains(text, "Second post") {
		t.Fatalf("invalid search: %s", text)
	}
}

func TestMCPFeedErrorsUseCurrentFeedStates(t *testing.T) {
	srv, feed, _ := mcpTestServer(t)
	message := "fetch failed"
	if ok, err := srv.db(nil).UpdateFeedState(feed.Id, model.UpdateFeedStateParams{LastError: &message}); err != nil || !ok {
		t.Fatal("could not seed feed state", err)
	}
	text, isErr := callTextResult(t, srv, "list_feed_errors", `{}`)
	if isErr || !strings.Contains(text, message) || !strings.Contains(text, feed.Title) {
		t.Fatalf("missing feed error: %s", text)
	}
}
