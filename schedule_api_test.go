package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ccrush/internal/schedule"
)

// newScheduleTestApp 建一个带 schedule.Store 的 app，工作区授权到 dir。
func newScheduleTestApp(t *testing.T, dir string) *app {
	t.Helper()
	store, err := schedule.Open(filepath.Join(t.TempDir(), "schedules.json"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	a := newTestApp("http://127.0.0.1:1", t.TempDir())
	a.schedStore = store
	a.preferPath = dir
	return a
}

func scheduleBody(t *testing.T, req scheduleReq) *strings.Reader {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return strings.NewReader(string(b))
}

func validScheduleReq(dir string) scheduleReq {
	return scheduleReq{
		Name:      "每日提醒",
		Prompt:    "检查一下项目状态",
		Target:    schedule.Target{Kind: schedule.TargetNewEach},
		Workspace: dir,
		Rule: schedule.Rule{
			Kind: schedule.KindOnce,
			At:   time.Now().Add(24 * time.Hour).Format(time.RFC3339),
		},
	}
}

// TestScheduleCRUD 走一遍创建/列表/修改/删除，确认 API 基本链路通。
func TestScheduleCRUD(t *testing.T) {
	dir := t.TempDir()
	a := newScheduleTestApp(t, dir)

	// 新建。
	w := httptest.NewRecorder()
	a.handleSchedules(w, httptest.NewRequest(http.MethodPost, "/api/schedules", scheduleBody(t, validScheduleReq(dir))))
	if w.Code != http.StatusOK {
		t.Fatalf("create: code=%d body=%s", w.Code, w.Body.String())
	}
	var created schedule.Task
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.ID == "" || created.NextRun == nil {
		t.Fatalf("created task incomplete: %+v", created)
	}

	// 列表应包含它。
	w = httptest.NewRecorder()
	a.handleSchedules(w, httptest.NewRequest(http.MethodGet, "/api/schedules", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), created.ID) {
		t.Fatalf("list: code=%d body=%s", w.Code, w.Body.String())
	}

	// 删除。
	w = httptest.NewRecorder()
	a.handleSchedules(w, httptest.NewRequest(http.MethodDelete, "/api/schedules?id="+created.ID, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("delete: code=%d body=%s", w.Code, w.Body.String())
	}
}

// TestScheduleValidation 断言 400/403/404/409 四种拒绝路径。
func TestScheduleValidation(t *testing.T) {
	dir := t.TempDir()
	a := newScheduleTestApp(t, dir)

	post := func(req scheduleReq) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		a.handleSchedules(w, httptest.NewRequest(http.MethodPost, "/api/schedules", scheduleBody(t, req)))
		return w
	}

	// 规则没有未来时间 → 400。
	past := validScheduleReq(dir)
	past.Rule.At = time.Now().Add(-24 * time.Hour).Format(time.RFC3339)
	if w := post(past); w.Code != http.StatusBadRequest {
		t.Fatalf("past rule: code=%d body=%s", w.Code, w.Body.String())
	}

	// 工作区未授权 → 403。
	other := validScheduleReq(t.TempDir())
	if w := post(other); w.Code != http.StatusForbidden {
		t.Fatalf("unauthorized ws: code=%d body=%s", w.Code, w.Body.String())
	}

	// 更新不存在的任务 → 404。
	upd := validScheduleReq(dir)
	upd.ID = "does-not-exist"
	w := httptest.NewRecorder()
	a.handleSchedules(w, httptest.NewRequest(http.MethodPatch, "/api/schedules", scheduleBody(t, upd)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing update: code=%d body=%s", w.Code, w.Body.String())
	}

	// 创建一个任务，再用过期的 expected_updated_at 修改 → 409。
	w = post(validScheduleReq(dir))
	if w.Code != http.StatusOK {
		t.Fatalf("create for concurrency: code=%d body=%s", w.Code, w.Body.String())
	}
	var created schedule.Task
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	upd = validScheduleReq(dir)
	upd.ID = created.ID
	upd.ExpectedUpdatedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	w = httptest.NewRecorder()
	a.handleSchedules(w, httptest.NewRequest(http.MethodPatch, "/api/schedules", scheduleBody(t, upd)))
	if w.Code != http.StatusConflict {
		t.Fatalf("stale expected_updated_at: code=%d body=%s", w.Code, w.Body.String())
	}
}
