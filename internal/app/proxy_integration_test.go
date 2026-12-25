package app_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KevinCFechtel/RSSProxy/internal/feed"
	"github.com/KevinCFechtel/RSSProxy/internal/testutil"
)

func TestPerFeedProxyLifecycleAndGroups(t *testing.T) {
	db := testutil.Database(t)
	ctx := context.Background()
	var directCalls, proxyCalls atomic.Int32
	respond := func(w http.ResponseWriter, r *http.Request, title string) {
		if r.Header.Get("If-None-Match") == `"same-validator"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"same-validator"`)
		_, _ = w.Write([]byte(sourceDocument(title, strings.TrimPrefix(r.URL.Path, "/"),
			"Mon, 16 Nov 2026 12:00:00 +0000", true)))
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directCalls.Add(1)
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("proxy credentials leaked to direct source")
		}
		respond(w, r, "Direct")
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls.Add(1)
		if !r.URL.IsAbs() || r.URL.Host != strings.TrimPrefix(origin.URL, "http://") ||
			r.URL.Path != "/selected" || r.Header.Get("Proxy-Authorization") == "" {
			t.Error("wrong feed routed through proxy")
		}
		respond(w, r, "Proxied")
	}))
	defer proxy.Close()
	c := feed.DefaultConfig()
	c.Name, c.Path, c.URL = "Selected", "/selected", origin.URL+"/selected"
	id, err := db.Save(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	h := handler(t, db)
	direct := parseResponse(t, get(h, "/selected", ""))
	firstGUID := direct.Feed.Items[0].GUID
	c, err = db.ByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL, _ := url.Parse(proxy.URL)
	proxyURL.User = url.UserPassword("proxy-user", "proxy-secret")
	c.ProxyURL = proxyURL.String()
	if _, err := db.Save(ctx, c); err != nil {
		t.Fatal(err)
	}
	// Recreate the application to also exercise persisted routing configuration.
	h = handler(t, db)
	proxied := parseResponse(t, get(h, "/selected", ""))
	if proxied.Feed.Items[0].Title != "Proxied" || proxied.Feed.Items[0].GUID != firstGUID {
		t.Fatal("proxy change reused a direct snapshot or changed article identity")
	}
	if parseResponse(t, get(h, "/selected", "")).Feed.Items[0].Title != "Proxied" {
		t.Fatal("proxy 304 lost the stored snapshot")
	}
	other := feed.DefaultConfig()
	other.Name, other.Path, other.URL = "Direct", "/direct", origin.URL+"/direct"
	otherID, err := db.Save(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	group := feed.DefaultConfig()
	group.Type, group.Name, group.Path = "group", "Mixed routes", "/group"
	group.SourceIDs = []int64{id, otherID}
	if _, err := db.Save(ctx, group); err != nil {
		t.Fatal(err)
	}
	merged := parseResponse(t, get(h, "/group", ""))
	if len(merged.Feed.Items) != 2 || directCalls.Load() != 2 || proxyCalls.Load() != 3 {
		t.Fatalf("group did not honor per-source proxy routes: direct=%d proxy=%d",
			directCalls.Load(), proxyCalls.Load())
	}
	c, err = db.ByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	c.ProxyURL = ""
	if _, err := db.Save(ctx, c); err != nil {
		t.Fatal(err)
	}
	restored := parseResponse(t, get(h, "/selected", ""))
	if restored.Feed.Items[0].Title != "Direct" || restored.Feed.Items[0].GUID != firstGUID ||
		directCalls.Load() != 3 || proxyCalls.Load() != 3 {
		t.Fatal("removing the proxy did not restore direct fetching with stable identity")
	}
}

func TestAdminPersistsFeedProxy(t *testing.T) {
	db := testutil.Database(t)
	ctx := context.Background()
	h := handler(t, db)
	w := adminRequest(h, http.MethodGet, "/admin/feeds/new", nil, nil, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `name="proxy_url"`) {
		t.Fatal("proxy field missing from administration")
	}
	cookie := w.Result().Cookies()[0]
	values := url.Values{
		"csrf": {cookie.Value}, "name": {"Selected"}, "path": {"/selected"},
		"url": {"https://example.org/rss"}, "proxy_url": {"http://proxy-user:proxy-secret@gost:8080"},
		"identity_source": {"guid"}, "identity_kind": {"full"},
	}
	saved := adminRequest(h, http.MethodPost, "/admin/feeds/save", values, cookie, "")
	if saved.Code != http.StatusSeeOther {
		t.Fatalf("proxy save failed: %d", saved.Code)
	}
	c, err := db.ByPath(ctx, "/selected")
	if err != nil || c.ProxyURL != values.Get("proxy_url") {
		t.Fatalf("proxy was not persisted: %v", err)
	}
	edit := adminRequest(h, http.MethodGet, fmt.Sprintf("/admin/feeds/%d", c.ID), nil, cookie, "")
	if !strings.Contains(edit.Body.String(), `value="http://proxy-user:proxy-secret@gost:8080"`) {
		t.Fatal("saved proxy missing from edit form")
	}
	list := adminRequest(h, http.MethodGet, "/admin/", nil, cookie, "")
	if strings.Contains(list.Body.String(), "proxy-secret") || !strings.Contains(list.Body.String(), "HTTP proxy configured") {
		t.Fatal("feed list exposed proxy secret or omitted routing status")
	}
	values.Set("id", fmt.Sprint(c.ID))
	values.Set("revision", fmt.Sprint(c.Revision))
	values.Set("proxy_url", "")
	saved = adminRequest(h, http.MethodPost, "/admin/feeds/save", values, cookie, "")
	if saved.Code != http.StatusSeeOther {
		t.Fatalf("proxy removal failed: %d", saved.Code)
	}
	c, err = db.ByPath(ctx, "/selected")
	if err != nil || c.ProxyURL != "" {
		t.Fatal("cleared proxy setting was not persisted")
	}
}
