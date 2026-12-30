package server

// MCP tools adapted from sroberts/yarr (MIT), commit
// f0112dd21a2199f6273d7fd2edc4e5aed544baaa, for the current upstream interfaces.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/nkanaev/yarr/src/content/htmlutil"
	"github.com/nkanaev/yarr/src/content/sanitizer"
	"github.com/nkanaev/yarr/src/server/middleware"
	"github.com/nkanaev/yarr/src/storage"
	"github.com/nkanaev/yarr/src/storage/model"
)

const mcpProtocolVersion = "2025-11-25"

var mcpSupportedVersions = map[string]bool{
	"2025-11-25": true,
	"2025-06-18": true,
	"2025-03-26": true,
}

const mcpMaxBody = 1 << 20
const mcpMaxContent = 50_000

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  interface{}     `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func rpcOK(id json.RawMessage, result interface{}) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: id, Result: result}
}
func rpcErr(id json.RawMessage, code int, message string) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}}
}

// Resolve both auth and storage through the upstream request-aware providers.
// Cookie authentication is intentionally not accepted on this API endpoint.
func (s *Server) mcpAuth(r *http.Request) bool {
	if s.Auth == nil {
		return false
	}
	parts := strings.Fields(r.Header.Get("Authorization"))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return false
	}
	expected := s.Auth.FeverAPIKey(r)
	return expected != "" && middleware.StringsEqual(parts[1], expected)
}

func mcpOriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") &&
		u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" &&
		strings.EqualFold(u.Host, r.Host)
}

// Stateless Streamable HTTP: JSON responses, no SSE stream or session IDs.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if !mcpOriginAllowed(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.mcpAuth(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	if version := r.Header.Get("MCP-Protocol-Version"); version != "" && !mcpSupportedVersions[version] {
		writeJSON(w, http.StatusBadRequest, rpcErr(nil, -32600, "unsupported protocol version"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcpMaxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		writeJSON(w, http.StatusBadRequest, rpcErr(nil, -32700, "parse error"))
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		writeJSON(w, http.StatusBadRequest, rpcErr(nil, -32600, "batch requests are not supported"))
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, rpcErr(nil, -32700, "parse error"))
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeJSON(w, http.StatusBadRequest, rpcErr(nil, -32600, "invalid request"))
		return
	}
	if len(req.ID) == 0 {
		// Notifications never execute tools, even if a client omits an id by mistake.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var id interface{}
	if json.Unmarshal(req.ID, &id) != nil {
		id = nil
	}
	switch id.(type) {
	case string, float64:
	default:
		writeJSON(w, http.StatusBadRequest, rpcErr(nil, -32600, "id must be a string or number"))
		return
	}
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) == 0 || bytes.Equal(bytes.TrimSpace(req.Params), []byte("null")) || json.Unmarshal(req.Params, &params) != nil {
			writeJSON(w, http.StatusOK, rpcErr(req.ID, -32602, "invalid initialize parameters"))
			return
		}
		version := mcpProtocolVersion
		if mcpSupportedVersions[params.ProtocolVersion] {
			version = params.ProtocolVersion
		}
		serverVersion := s.Version
		if serverVersion == "" {
			serverVersion = "dev"
		}
		writeJSON(w, http.StatusOK, rpcOK(req.ID, map[string]interface{}{
			"protocolVersion": version,
			"serverInfo":      map[string]interface{}{"name": "yarr", "version": serverVersion},
			"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
		}))
	case "ping":
		writeJSON(w, http.StatusOK, rpcOK(req.ID, map[string]interface{}{}))
	case "tools/list":
		writeJSON(w, http.StatusOK, rpcOK(req.ID, map[string]interface{}{"tools": mcpToolList()}))
	case "tools/call":
		session := &mcpSession{server: s, request: r, db: s.db(r)}
		writeJSON(w, http.StatusOK, session.mcpToolsCall(req.ID, req.Params))
	default:
		writeJSON(w, http.StatusOK, rpcErr(req.ID, -32601, "method not found"))
	}
}

type mcpSession struct {
	server  *Server
	request *http.Request
	db      storage.Storage
}

func mcpToolList() []map[string]interface{} {
	tools := make([]map[string]interface{}, 0, len(mcpTools))
	for _, tool := range mcpTools {
		readOnly := strings.HasPrefix(tool.Name, "list_") || tool.Name == "get_article"
		destructive := tool.Name == "unsubscribe" || tool.Name == "delete_folder" || tool.Name == "mark_all_read" || tool.Name == "unstar"
		tools = append(tools, map[string]interface{}{
			"name": tool.Name, "description": tool.Description, "inputSchema": tool.InputSchema,
			"annotations": map[string]interface{}{
				"readOnlyHint": readOnly, "destructiveHint": destructive,
				"openWorldHint": tool.Name == "subscribe" || tool.Name == "refresh_feeds",
			},
		})
	}
	return tools
}

func validateMCPArguments(tool toolDef, args json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil || fields == nil {
		return errors.New("arguments must be an object")
	}
	schema := tool.InputSchema.(map[string]interface{})
	props := schema["properties"].(map[string]interface{})
	for key, value := range fields {
		if _, ok := props[key]; !ok {
			return fmt.Errorf("unknown argument %q", key)
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return fmt.Errorf("%q must not be null", key)
		}
	}
	if required, ok := schema["required"].([]string); ok {
		for _, key := range required {
			if _, ok := fields[key]; !ok {
				return fmt.Errorf("%q is required", key)
			}
		}
	}
	return nil
}

// --- tools ---

type toolDef struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema interface{} `json:"inputSchema"`
}

func obj(props map[string]interface{}, required ...string) map[string]interface{} {
	if props == nil {
		// A nil map encodes as null, and MCP requires properties to be an
		// object: Claude rejects the whole tools/list over a single null.
		props = map[string]interface{}{}
	}
	schema := map[string]interface{}{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

var idSchema = obj(map[string]interface{}{
	"id": map[string]interface{}{"type": "integer", "description": "article id"},
}, "id")

var mcpTools = []toolDef{
	{"list_feeds", "List all subscribed feeds with their folder and unread/starred counts.", obj(nil)},
	{"list_folders", "List all folders.", obj(nil)},
	{"list_articles", "List articles, newest first. Filter by feed, folder, status, or a full-text search. Returns a compact list without article bodies; use get_article for the full text.", obj(map[string]interface{}{
		"feed_id":      map[string]interface{}{"type": "integer", "description": "only articles from this feed"},
		"folder_id":    map[string]interface{}{"type": "integer", "description": "only articles from feeds in this folder"},
		"status":       map[string]interface{}{"type": "string", "enum": []string{"unread", "read", "starred"}, "description": "only articles with this status"},
		"search":       map[string]interface{}{"type": "string", "description": "full-text search over title and content"},
		"limit":        map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 100, "default": 20},
		"after":        map[string]interface{}{"type": "integer", "minimum": 1, "description": "continue after this article id using the same filters and order"},
		"newest_first": map[string]interface{}{"type": "boolean", "default": true},
	})},
	{"get_article", "Get the full text of one article by id.", idSchema},
	{"mark_read", "Mark an article as read.", idSchema},
	{"mark_unread", "Mark an article as unread.", idSchema},
	{"star", "Star an article.", idSchema},
	{"unstar", "Remove the star from an article (marks it read).", idSchema},
	{"mark_all_read", "Mark every article as read, optionally limited to one feed or folder.", obj(map[string]interface{}{
		"feed_id":   map[string]interface{}{"type": "integer", "description": "limit to this feed"},
		"folder_id": map[string]interface{}{"type": "integer", "description": "limit to this folder"},
	})},

	// --- library management ---
	{"subscribe", "Subscribe to a feed by URL. The URL may point at a feed or a web page (the feed is auto-discovered). If the page exposes several feeds, the candidates are returned so you can subscribe to a specific one.", obj(map[string]interface{}{
		"url":       map[string]interface{}{"type": "string", "description": "feed or web page URL"},
		"folder_id": map[string]interface{}{"type": "integer", "description": "optional folder to file the feed under"},
	}, "url")},
	{"unsubscribe", "Delete a feed and all its articles.", obj(map[string]interface{}{
		"feed_id": map[string]interface{}{"type": "integer", "description": "feed id"},
	}, "feed_id")},
	{"rename_feed", "Rename a feed.", obj(map[string]interface{}{
		"feed_id": map[string]interface{}{"type": "integer", "description": "feed id"},
		"title":   map[string]interface{}{"type": "string", "description": "new title"},
	}, "feed_id", "title")},
	{"move_feed", "Move a feed into a folder, or to no folder (omit folder_id).", obj(map[string]interface{}{
		"feed_id":   map[string]interface{}{"type": "integer", "description": "feed id"},
		"folder_id": map[string]interface{}{"type": "integer", "description": "destination folder id; omit to remove from any folder"},
	}, "feed_id")},
	{"create_folder", "Create a folder.", obj(map[string]interface{}{
		"title": map[string]interface{}{"type": "string", "description": "folder title"},
	}, "title")},
	{"rename_folder", "Rename a folder.", obj(map[string]interface{}{
		"folder_id": map[string]interface{}{"type": "integer", "description": "folder id"},
		"title":     map[string]interface{}{"type": "string", "description": "new title"},
	}, "folder_id", "title")},
	{"delete_folder", "Delete a folder. Its feeds are kept and moved to no folder.", obj(map[string]interface{}{
		"folder_id": map[string]interface{}{"type": "integer", "description": "folder id"},
	}, "folder_id")},
	{"refresh_feeds", "Trigger a background refresh of all feeds now.", obj(nil)},
	{"list_feed_errors", "List feeds that failed to fetch, with their error messages.", obj(nil)},
}

func textResult(text string, isError bool) map[string]interface{} {
	return map[string]interface{}{
		"content": []map[string]interface{}{{"type": "text", "text": text}},
		"isError": isError,
	}
}

func (s *mcpSession) mcpToolsCall(id, params json.RawMessage) rpcResponse {
	var call struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &call); err != nil || call.Name == "" {
		return rpcErr(id, -32602, "invalid params: tool name is required")
	}

	var definition *toolDef
	for i := range mcpTools {
		if mcpTools[i].Name == call.Name {
			definition = &mcpTools[i]
			break
		}
	}
	if definition == nil {
		return rpcErr(id, -32602, "unknown tool: "+call.Name)
	}
	if len(call.Arguments) == 0 {
		call.Arguments = json.RawMessage(`{}`)
	}
	if err := validateMCPArguments(*definition, call.Arguments); err != nil {
		return rpcOK(id, textResult("invalid arguments: "+err.Error(), true))
	}

	var result map[string]interface{}
	switch call.Name {
	case "list_feeds":
		result = s.toolListFeeds()
	case "list_folders":
		result = s.toolListFolders()
	case "list_articles":
		result = s.toolListArticles(call.Arguments)
	case "get_article":
		result = s.toolGetArticle(call.Arguments)
	case "mark_read":
		result = s.toolSetStatus(call.Arguments, model.READ, "read")
	case "mark_unread":
		result = s.toolSetStatus(call.Arguments, model.UNREAD, "unread")
	case "star":
		result = s.toolSetStatus(call.Arguments, model.STARRED, "starred")
	case "unstar":
		result = s.toolSetStatus(call.Arguments, model.READ, "unstarred")
	case "mark_all_read":
		result = s.toolMarkAllRead(call.Arguments)
	case "subscribe":
		result = s.toolSubscribe(call.Arguments)
	case "unsubscribe":
		result = s.toolUnsubscribe(call.Arguments)
	case "rename_feed":
		result = s.toolRenameFeed(call.Arguments)
	case "move_feed":
		result = s.toolMoveFeed(call.Arguments)
	case "create_folder":
		result = s.toolCreateFolder(call.Arguments)
	case "rename_folder":
		result = s.toolRenameFolder(call.Arguments)
	case "delete_folder":
		result = s.toolDeleteFolder(call.Arguments)
	case "refresh_feeds":
		result = s.toolRefreshFeeds()
	case "list_feed_errors":
		result = s.toolListFeedErrors()
	default:
		return rpcErr(id, -32602, "unknown tool: "+call.Name)
	}
	return rpcOK(id, result)
}

// itemID unmarshals the common {"id": N} argument shape.
func itemID(args json.RawMessage) (int64, bool) {
	var a struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(args, &a) != nil || a.ID <= 0 {
		return 0, false
	}
	return a.ID, true
}

func (s *mcpSession) toolListFeeds() map[string]interface{} {
	feeds := s.db.ListFeeds()
	if len(feeds) == 0 {
		return textResult("no feeds subscribed", false)
	}
	stats := make(map[int64]model.FeedStat)
	for _, st := range s.db.FeedStats() {
		stats[st.FeedId] = st
	}
	folders := make(map[int64]string)
	for _, f := range s.db.ListFolders() {
		folders[f.Id] = f.Title
	}
	var b strings.Builder
	for _, f := range feeds {
		folder := "none"
		if f.FolderId != nil {
			if name, ok := folders[*f.FolderId]; ok {
				folder = name
			}
		}
		st := stats[f.Id]
		fmt.Fprintf(&b, "[%d] %s — %s (folder: %s, unread: %d, starred: %d)\n",
			f.Id, f.Title, f.FeedLink, folder, st.UnreadCount, st.StarredCount)
	}
	return textResult(strings.TrimRight(b.String(), "\n"), false)
}

func (s *mcpSession) toolListFolders() map[string]interface{} {
	folders := s.db.ListFolders()
	if len(folders) == 0 {
		return textResult("no folders", false)
	}
	var b strings.Builder
	for _, f := range folders {
		fmt.Fprintf(&b, "[%d] %s\n", f.Id, f.Title)
	}
	return textResult(strings.TrimRight(b.String(), "\n"), false)
}

func (s *mcpSession) toolListArticles(args json.RawMessage) map[string]interface{} {
	var a struct {
		FeedID      *int64  `json:"feed_id"`
		FolderID    *int64  `json:"folder_id"`
		Status      *string `json:"status"`
		Search      *string `json:"search"`
		Limit       *int    `json:"limit"`
		NewestFirst *bool   `json:"newest_first"`
		After       *int64  `json:"after"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return textResult("invalid arguments: "+err.Error(), true)
		}
	}

	filter := model.ItemFilter{FeedID: a.FeedID, FolderID: a.FolderID, Search: a.Search, After: a.After}
	if a.Status != nil {
		status, ok := model.StatusValues[*a.Status]
		if !ok {
			return textResult("invalid status: must be one of unread, read, starred", true)
		}
		filter.Status = &status
	}

	limit := 20
	if a.Limit != nil {
		limit = *a.Limit
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	newestFirst := true
	if a.NewestFirst != nil {
		newestFirst = *a.NewestFirst
	}

	items := s.db.ListItems(filter, limit, newestFirst, false)
	if len(items) == 0 {
		return textResult("no articles match", false)
	}
	titles := make(map[int64]string)
	for _, f := range s.db.ListFeeds() {
		titles[f.Id] = f.Title
	}
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "- [%d] %s — %s (%s, %s) %s\n",
			it.Id, it.Title, titles[it.FeedId],
			model.StatusRepresentations[it.Status],
			it.Date.Format("2006-01-02 15:04"), it.Link)
	}
	return textResult(strings.TrimRight(b.String(), "\n"), false)
}

func (s *mcpSession) toolGetArticle(args json.RawMessage) map[string]interface{} {
	id, ok := itemID(args)
	if !ok {
		return textResult("invalid arguments: 'id' (integer) is required", true)
	}
	item := s.db.GetItem(id)
	if item == nil {
		return textResult(fmt.Sprintf("article %d not found", id), true)
	}

	// Resolve relative links against the feed, mirroring handleItem.
	if !htmlutil.IsAPossibleLink(item.Link) {
		if feed := s.db.GetFeed(item.FeedId); feed != nil {
			item.Link = htmlutil.AbsoluteUrl(item.Link, feed.Link)
		}
	}
	text := htmlutil.ExtractText(sanitizer.Sanitize(item.Link, item.Content))
	text = strings.TrimSpace(text)
	if runes := []rune(text); len(runes) > mcpMaxContent {
		text = string(runes[:mcpMaxContent]) + "\n\n[truncated]"
	}

	feedTitle := ""
	if feed := s.db.GetFeed(item.FeedId); feed != nil {
		feedTitle = feed.Title
	}
	var b strings.Builder
	fmt.Fprintf(&b, "id: %d\n", item.Id)
	fmt.Fprintf(&b, "title: %s\n", item.Title)
	fmt.Fprintf(&b, "feed: %s\n", feedTitle)
	fmt.Fprintf(&b, "date: %s\n", item.Date.Format("2006-01-02 15:04"))
	fmt.Fprintf(&b, "status: %s\n", model.StatusRepresentations[item.Status])
	fmt.Fprintf(&b, "link: %s\n", item.Link)
	b.WriteString(text)
	return textResult(b.String(), false)
}

func (s *mcpSession) toolSetStatus(args json.RawMessage, status model.ItemStatus, verb string) map[string]interface{} {
	id, ok := itemID(args)
	if !ok {
		return textResult("invalid arguments: 'id' (integer) is required", true)
	}
	if s.db.GetItem(id) == nil {
		return textResult(fmt.Sprintf("article %d not found", id), true)
	}
	if !s.db.UpdateItem(id, model.UpdateItemParams{Status: &status}) {
		return textResult("could not update article", true)
	}
	return textResult(fmt.Sprintf("marked article %d as %s", id, verb), false)
}

func (s *mcpSession) toolMarkAllRead(args json.RawMessage) map[string]interface{} {
	var a struct {
		FeedID   *int64 `json:"feed_id"`
		FolderID *int64 `json:"folder_id"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return textResult("invalid arguments: "+err.Error(), true)
		}
	}
	if a.FeedID != nil && (*a.FeedID <= 0 || s.db.GetFeed(*a.FeedID) == nil) {
		return textResult("feed not found", true)
	}
	if a.FolderID != nil && !s.folderExists(*a.FolderID) {
		return textResult("folder not found", true)
	}
	if !s.db.MarkItemsRead(model.MarkFilter{FeedID: a.FeedID, FolderID: a.FolderID}) {
		return textResult("could not mark articles read", true)
	}
	switch {
	case a.FeedID != nil:
		return textResult(fmt.Sprintf("marked all articles in feed %d as read", *a.FeedID), false)
	case a.FolderID != nil:
		return textResult(fmt.Sprintf("marked all articles in folder %d as read", *a.FolderID), false)
	default:
		return textResult("marked all articles as read", false)
	}
}

// --- library management tools ---

func (s *mcpSession) folderExists(id int64) bool {
	for _, f := range s.db.ListFolders() {
		if f.Id == id {
			return true
		}
	}
	return false
}

func (s *mcpSession) toolSubscribe(args json.RawMessage) map[string]interface{} {
	var a struct {
		URL      string `json:"url"`
		FolderID *int64 `json:"folder_id"`
	}
	if json.Unmarshal(args, &a) != nil || strings.TrimSpace(a.URL) == "" {
		return textResult("invalid arguments: 'url' (string) is required", true)
	}
	if a.FolderID != nil && !s.folderExists(*a.FolderID) {
		return textResult(fmt.Sprintf("folder %d not found", *a.FolderID), true)
	}

	u, err := url.Parse(a.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return textResult("url must be an absolute HTTP or HTTPS URL", true)
	}
	if s.server.Ingestor == nil {
		return textResult("feed subscription is unavailable", true)
	}
	result, err := s.server.Ingestor.AddFeed(s.request.Context(), s.db, FeedLink{URL: a.URL})
	if err != nil {
		return textResult("could not subscribe to feed", true)
	}
	if len(result.Choices) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "%s exposes multiple feeds — call subscribe again with one of these URLs:\n", a.URL)
		for _, choice := range result.Choices {
			fmt.Fprintf(&b, "- %s — %s\n", choice.Title, choice.URL)
		}
		return textResult(strings.TrimRight(b.String(), "\n"), false)
	}
	feed := result.Feed
	if feed == nil {
		return textResult("no feed found at "+a.URL, true)
	}
	if a.FolderID != nil {
		ok, err := s.db.UpdateFeed(feed.Id, model.UpdateFeedParams{FolderID: model.SetNullable(a.FolderID)})
		if err != nil || !ok {
			return textResult("feed subscribed, but could not move it to the folder", true)
		}
	}

	return textResult(fmt.Sprintf("subscribed to feed %d: %s (%s)", feed.Id, feed.Title, feed.FeedLink), false)
}

func (s *mcpSession) toolUnsubscribe(args json.RawMessage) map[string]interface{} {
	var a struct {
		FeedID int64 `json:"feed_id"`
	}
	if json.Unmarshal(args, &a) != nil || a.FeedID <= 0 {
		return textResult("invalid arguments: 'feed_id' (integer) is required", true)
	}
	feed := s.db.GetFeed(a.FeedID)
	if feed == nil {
		return textResult(fmt.Sprintf("feed %d not found", a.FeedID), true)
	}
	if !s.db.DeleteFeed(a.FeedID) {
		return textResult("could not delete feed", true)
	}
	return textResult(fmt.Sprintf("unsubscribed from feed %d: %s", a.FeedID, feed.Title), false)
}

func (s *mcpSession) toolRenameFeed(args json.RawMessage) map[string]interface{} {
	var a struct {
		FeedID int64  `json:"feed_id"`
		Title  string `json:"title"`
	}
	if json.Unmarshal(args, &a) != nil || a.FeedID <= 0 || strings.TrimSpace(a.Title) == "" {
		return textResult("invalid arguments: 'feed_id' (integer) and 'title' (non-empty string) are required", true)
	}
	if s.db.GetFeed(a.FeedID) == nil {
		return textResult(fmt.Sprintf("feed %d not found", a.FeedID), true)
	}
	if ok, err := s.db.UpdateFeed(a.FeedID, model.UpdateFeedParams{Title: &a.Title}); err != nil || !ok {
		return textResult("could not rename feed", true)
	}
	return textResult(fmt.Sprintf("renamed feed %d to %q", a.FeedID, a.Title), false)
}

func (s *mcpSession) toolMoveFeed(args json.RawMessage) map[string]interface{} {
	var a struct {
		FeedID   int64  `json:"feed_id"`
		FolderID *int64 `json:"folder_id"`
	}
	if json.Unmarshal(args, &a) != nil || a.FeedID <= 0 {
		return textResult("invalid arguments: 'feed_id' (integer) is required", true)
	}
	if s.db.GetFeed(a.FeedID) == nil {
		return textResult(fmt.Sprintf("feed %d not found", a.FeedID), true)
	}
	if a.FolderID != nil && !s.folderExists(*a.FolderID) {
		return textResult(fmt.Sprintf("folder %d not found", *a.FolderID), true)
	}
	if ok, err := s.db.UpdateFeed(a.FeedID, model.UpdateFeedParams{FolderID: model.SetNullable(a.FolderID)}); err != nil || !ok {
		return textResult("could not move feed", true)
	}
	if a.FolderID != nil {
		return textResult(fmt.Sprintf("moved feed %d to folder %d", a.FeedID, *a.FolderID), false)
	}
	return textResult(fmt.Sprintf("removed feed %d from its folder", a.FeedID), false)
}

func (s *mcpSession) toolCreateFolder(args json.RawMessage) map[string]interface{} {
	var a struct {
		Title string `json:"title"`
	}
	if json.Unmarshal(args, &a) != nil || strings.TrimSpace(a.Title) == "" {
		return textResult("invalid arguments: 'title' (non-empty string) is required", true)
	}
	folder := s.db.CreateFolder(a.Title)
	if folder == nil {
		return textResult("could not create folder (a folder with that title may already exist)", true)
	}
	return textResult(fmt.Sprintf("created folder %d: %s", folder.Id, folder.Title), false)
}

func (s *mcpSession) toolRenameFolder(args json.RawMessage) map[string]interface{} {
	var a struct {
		FolderID int64  `json:"folder_id"`
		Title    string `json:"title"`
	}
	if json.Unmarshal(args, &a) != nil || a.FolderID <= 0 || strings.TrimSpace(a.Title) == "" {
		return textResult("invalid arguments: 'folder_id' (integer) and 'title' (non-empty string) are required", true)
	}
	if !s.folderExists(a.FolderID) {
		return textResult(fmt.Sprintf("folder %d not found", a.FolderID), true)
	}
	if ok, err := s.db.UpdateFolder(a.FolderID, model.UpdateFolderParams{Title: &a.Title}); err != nil || !ok {
		return textResult("could not rename folder (the title may already exist)", true)
	}
	return textResult(fmt.Sprintf("renamed folder %d to %q", a.FolderID, a.Title), false)
}

func (s *mcpSession) toolDeleteFolder(args json.RawMessage) map[string]interface{} {
	var a struct {
		FolderID int64 `json:"folder_id"`
	}
	if json.Unmarshal(args, &a) != nil || a.FolderID <= 0 {
		return textResult("invalid arguments: 'folder_id' (integer) is required", true)
	}
	if !s.folderExists(a.FolderID) {
		return textResult(fmt.Sprintf("folder %d not found", a.FolderID), true)
	}
	if !s.db.DeleteFolder(a.FolderID) {
		return textResult("could not delete folder", true)
	}
	return textResult(fmt.Sprintf("deleted folder %d", a.FolderID), false)
}

func (s *mcpSession) toolRefreshFeeds() map[string]interface{} {
	if s.server.Scheduler == nil {
		return textResult("feed refresh is unavailable", true)
	}
	s.server.Scheduler.RefreshFeeds()
	return textResult("started a background refresh of all feeds", false)
}

func (s *mcpSession) toolListFeedErrors() map[string]interface{} {
	states, err := s.db.ListFeedStates()
	if err != nil {
		return textResult("could not read feed errors", true)
	}
	errors := make(map[int64]string)
	for _, state := range states {
		if state.LastError != "" {
			errors[state.FeedID] = state.LastError
		}
	}
	if len(errors) == 0 {
		return textResult("no feed errors", false)
	}
	titles := make(map[int64]string)
	for _, f := range s.db.ListFeeds() {
		titles[f.Id] = f.Title
	}
	var b strings.Builder
	for id, msg := range errors {
		fmt.Fprintf(&b, "[%d] %s — %s\n", id, titles[id], msg)
	}
	return textResult(strings.TrimRight(b.String(), "\n"), false)
}
