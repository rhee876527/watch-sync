package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"
)

func newActionTestServer(t *testing.T) (*Server, *Store) {
	t.Helper()
	st, err := OpenStore(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return NewServer(st, true), st
}

func hasSelector(body, sel string) bool {
	return strings.Contains(body, "data: selector "+sel+"\n")
}

func TestPartialSettingsSeedsSignalsAndKeepsFormAttributeFree(t *testing.T) {
	sv, st := newActionTestServer(t)
	if err := st.SetSetting("interval", 120); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting("jellyfin.push", false); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/partials/settings", nil)
	sv.partialSettings(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: datastar-patch-signals") {
		t.Fatalf("settings load must patch signals first:\n%s", body)
	}
	if !strings.Contains(body, `"interval":120`) || !strings.Contains(body, `"push":false`) {
		t.Fatalf("settings load must seed stored values:\n%s", body)
	}
	if strings.Contains(body, "data-signals") {
		t.Fatalf("settings form must not declare data-signals:\n%s", body)
	}
	if !hasSelector(body, "#settings") {
		t.Fatalf("settings load must patch #settings:\n%s", body)
	}
}

func TestTogglePushPatchesAllConsumers(t *testing.T) {
	sv, st := newActionTestServer(t)
	if err := st.SetSetting("jellyfin.push", true); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/actions/toggle-push", strings.NewReader(`{"target":"jellyfin","tab":"actions"}`))
	sv.togglePush(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !hasSelector(body, "#actions-controls") {
		t.Fatalf("toggle must patch controls:\n%s", body)
	}
	if hasSelector(body, "#actions") {
		t.Fatalf("toggle must not overwrite whole #actions:\n%s", body)
	}
	if !hasSelector(body, "#dashboard") {
		t.Fatalf("toggle must patch dashboard:\n%s", body)
	}
	if !strings.Contains(body, `"jellyfin":{"push":false}`) {
		t.Fatalf("toggle must patch the settings signal:\n%s", body)
	}
	if !strings.Contains(body, "Push to Jellyfin: off") {
		t.Fatalf("toggle must update the controls label:\n%s", body)
	}
	v, ok, err := st.GetSetting("jellyfin.push")
	if err != nil || !ok {
		t.Fatalf("read setting: ok=%v err=%v", ok, err)
	}
	var got bool
	if err := json.Unmarshal(v, &got); err != nil || got {
		t.Fatalf("stored jellyfin.push=%v want false (err=%v)", got, err)
	}
}

func TestSaveSettingsInvalidOnlyPatchesStatus(t *testing.T) {
	sv, st := newActionTestServer(t)
	if err := st.SetSetting("jellyfin.push", true); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/settings/save", strings.NewReader(
		`{"tab":"settings","interval":-5,"jellyfin":{"push":false}}`))
	sv.saveSettings(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !hasSelector(body, "#settings-status") {
		t.Fatalf("invalid save must patch status:\n%s", body)
	}
	if !strings.Contains(body, "interval must be a non-negative integer") {
		t.Fatalf("invalid save must show the error:\n%s", body)
	}
	for _, sel := range []string{"#settings", "#actions-controls", "#dashboard"} {
		if hasSelector(body, sel) {
			t.Fatalf("invalid save must not patch %s:\n%s", sel, body)
		}
	}
	if strings.Contains(body, "datastar-patch-signals") {
		t.Fatalf("invalid save must not reset user signals:\n%s", body)
	}
	v, _, _ := st.GetSetting("jellyfin.push")
	var got bool
	_ = json.Unmarshal(v, &got)
	if !got {
		t.Fatal("invalid save must not write partial settings")
	}
}

func TestSaveSettingsValidPatchesSignalsConsumersAndStatus(t *testing.T) {
	sv, st := newActionTestServer(t)
	if err := st.SetSetting("jellyfin.push", true); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/settings/save", strings.NewReader(
		`{"tab":"settings","interval":120,"theme":"dark","jellyfin":{"push":false,"url":"http://example.test:8096"}}`))
	sv.saveSettings(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "datastar-patch-signals") ||
		!strings.Contains(body, `"interval":120`) ||
		!strings.Contains(body, `"push":false`) ||
		!strings.Contains(body, `"theme":"dark"`) {
		t.Fatalf("valid save must patch normalized settings signals:\n%s", body)
	}
	if !hasSelector(body, "#settings-status") || !strings.Contains(body, "Saved") {
		t.Fatalf("valid save must patch status:\n%s", body)
	}
	if !hasSelector(body, "#actions-controls") || !strings.Contains(body, "Push to Jellyfin: off") {
		t.Fatalf("valid save must patch actions controls:\n%s", body)
	}
	if !hasSelector(body, "#dashboard") || !strings.Contains(body, "auto-push off") {
		t.Fatalf("valid save must patch dashboard:\n%s", body)
	}
	if hasSelector(body, "#settings") {
		t.Fatalf("valid save must not replace the settings form:\n%s", body)
	}
	if strings.Contains(body, "data-signals") {
		t.Fatalf("settings form must not render data-signals:\n%s", body)
	}
	v, _, _ := st.GetSetting("jellyfin.push")
	var got bool
	_ = json.Unmarshal(v, &got)
	if got {
		t.Fatal("valid save must persist jellyfin.push=false")
	}
}

func TestMirrorConfirmFailureShowsDismissibleResultNotControlsReplace(t *testing.T) {
	sv, _ := newActionTestServer(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/actions/push", strings.NewReader(
		`{"direction":"jellyfin->stremio","mode":"mirror","confirmed":""}`))
	sv.runPush(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !hasSelector(body, "#actions-result") {
		t.Fatalf("mirror warning must patch result area:\n%s", body)
	}
	if !strings.Contains(body, "Mirror requires typing OVERWRITE to confirm.") ||
		!strings.Contains(body, `data-on:click="$showActionResult = false"`) ||
		!strings.Contains(body, `"showActionResult":true`) {
		t.Fatalf("mirror warning must be dismissible:\n%s", body)
	}
	if hasSelector(body, "#actions-controls") || hasSelector(body, "#actions") {
		t.Fatalf("mirror warning must not replace controls:\n%s", body)
	}
}

func TestSyncPatchesDismissibleResultDashboardAndLogs(t *testing.T) {
	sv, _ := newActionTestServer(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/actions/sync", strings.NewReader(`{}`))
	sv.runSync(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !hasSelector(body, "#actions-result") || !strings.Contains(body, "Run result") {
		t.Fatalf("sync must patch the result card:\n%s", body)
	}
	if !strings.Contains(body, `data-on:click="$showActionResult = false"`) ||
		!strings.Contains(body, `"showActionResult":true`) {
		t.Fatalf("sync result must be dismissible:\n%s", body)
	}
	if !hasSelector(body, "#dashboard") {
		t.Fatalf("sync must refresh dashboard:\n%s", body)
	}
	if !hasSelector(body, "#logs") {
		t.Fatalf("sync must refresh logs:\n%s", body)
	}
	for _, sel := range []string{"#actions", "#actions-controls", "#settings", "#settings-status"} {
		if hasSelector(body, sel) {
			t.Fatalf("sync must not replace %s:\n%s", sel, body)
		}
	}
}

func TestDryRunResultDoesNotTouchLogsOrItems(t *testing.T) {
	sv, _ := newActionTestServer(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/actions/dry-run", strings.NewReader(`{}`))
	sv.runDryRun(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !hasSelector(body, "#actions-result") || !strings.Contains(body, `"showActionResult":true`) {
		t.Fatalf("dry run must show its result:\n%s", body)
	}
	for _, sel := range []string{"#actions", "#actions-controls", "#logs", "#items-body"} {
		if hasSelector(body, sel) {
			t.Fatalf("dry run must not patch %s:\n%s", sel, body)
		}
	}
}

func TestManualPushPatchesDismissibleResultDashboardAndLogs(t *testing.T) {
	sv, _ := newActionTestServer(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/actions/push", strings.NewReader(
		`{"direction":"stremio->jellyfin","mode":"monotonic"}`))
	sv.runPush(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !hasSelector(body, "#actions-result") || !strings.Contains(body, "Run result") {
		t.Fatalf("push must patch the result card:\n%s", body)
	}
	if !strings.Contains(body, `data-on:click="$showActionResult = false"`) ||
		!strings.Contains(body, `"showActionResult":true`) {
		t.Fatalf("push result must be dismissible:\n%s", body)
	}
	if !hasSelector(body, "#dashboard") || !hasSelector(body, "#logs") {
		t.Fatalf("push must refresh dashboard and logs:\n%s", body)
	}
	for _, sel := range []string{"#actions", "#actions-controls", "#settings", "#settings-status"} {
		if hasSelector(body, sel) {
			t.Fatalf("push must not replace %s:\n%s", sel, body)
		}
	}
}

func TestTraktImportShowsResultWithoutReplacingControls(t *testing.T) {
	sv, _ := newActionTestServer(t)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("x", "y"); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/actions/import-trakt", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	sv.runTraktImport(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !hasSelector(body, "#actions-result") || !strings.Contains(body, "Trakt import") {
		t.Fatalf("trakt import must patch result area:\n%s", body)
	}
	if !strings.Contains(body, `data-on:click="$showActionResult = false"`) ||
		!strings.Contains(body, `"showActionResult":true`) {
		t.Fatalf("trakt result must be dismissible:\n%s", body)
	}
	if !hasSelector(body, "#dashboard") {
		t.Fatalf("trakt import must refresh dashboard counts:\n%s", body)
	}
	for _, sel := range []string{"#actions-controls", "#actions"} {
		if hasSelector(body, sel) {
			t.Fatalf("trakt import must not replace controls (%s):\n%s", sel, body)
		}
	}
}
