package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func decodeNoImages(t *testing.T, body []byte) bool {
	t.Helper()

	var payload struct {
		NoImages *bool `json:"noImages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("解析响应失败: %v：%s", err, body)
	}
	if payload.NoImages == nil {
		t.Fatalf("响应缺少 noImages 字段（前端会判不出真值）：%s", body)
	}
	return *payload.NoImages
}

// TestNoImagesAPI 钉住 GET/POST /api/settings/no-images：
// 默认关、写后回显并落库、显式 false 能关掉、缺字段不许静默当作关闭。
func TestNoImagesAPI(t *testing.T) {
	srv, st := newSettingsTestServer(t)

	// 默认关。
	rec := httptestGet(t, srv, "/api/settings/no-images")
	if rec.Code != http.StatusOK {
		t.Fatalf("读取默认值应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if decodeNoImages(t, rec.Body.Bytes()) {
		t.Fatal("默认应为 false")
	}

	// 开启：响应回显 true，库里也真是 true。
	rec = doWrite(t, srv, http.MethodPost, "/api/settings/no-images", `{"noImages":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("开启应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !decodeNoImages(t, rec.Body.Bytes()) {
		t.Fatal("开启响应应回显 true")
	}
	on, err := st.GetNoImages(t.Context())
	if err != nil || !on {
		t.Fatalf("开启后库里应为 true，实际 on=%v err=%v", on, err)
	}

	// GET 读到的是刚存的值（bfcache 对真值走这条）。
	rec = httptestGet(t, srv, "/api/settings/no-images")
	if !decodeNoImages(t, rec.Body.Bytes()) {
		t.Fatal("GET 应读到 true")
	}

	// 关闭：响应回显 false，库里也清掉。
	rec = doWrite(t, srv, http.MethodPost, "/api/settings/no-images", `{"noImages":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("关闭应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if decodeNoImages(t, rec.Body.Bytes()) {
		t.Fatal("关闭响应应回显 false")
	}
	on, err = st.GetNoImages(t.Context())
	if err != nil || on {
		t.Fatalf("关闭后库里应为 false，实际 on=%v err=%v", on, err)
	}

	// 缺字段：400，而且不能把已有设置改掉。
	if err := st.SetNoImages(t.Context(), true); err != nil {
		t.Fatalf("准备数据失败: %v", err)
	}
	rec = doWrite(t, srv, http.MethodPost, "/api/settings/no-images", `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺字段应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	on, err = st.GetNoImages(t.Context())
	if err != nil || !on {
		t.Fatalf("缺字段的坏请求不该改掉已开的设置，实际 on=%v err=%v", on, err)
	}

	// 非法 JSON：400。
	rec = doWrite(t, srv, http.MethodPost, "/api/settings/no-images", `{"noImages":`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 JSON 应 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestNoImagesRenderedOnPages 钉住首帧：开关存服务端后，<html> 上的 class 与
// 设置页复选框的 checked 都由模板按 .NoImages 渲染，不靠 JS 或 localStorage。
func TestNoImagesRenderedOnPages(t *testing.T) {
	srv, _ := newSettingsTestServer(t)

	// 关闭时：<html> 不带 class，复选框不勾。
	rec := httptestGet(t, srv, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("首页应 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `<html lang="zh-CN">`) {
		t.Fatal(`默认关闭时首页应是 <html lang="zh-CN">`)
	}
	code, html := getSettings(t, srv)
	if code != http.StatusOK {
		t.Fatalf("设置页应 200，实际 %d", code)
	}
	if strings.Contains(html, `data-pref="noImages" checked`) {
		t.Fatal("默认关闭时设置页复选框不该是 checked")
	}

	// 开启后：首页与设置页的 <html> 都带 no-images，复选框勾上，且文案说明存在服务端。
	if rec := doWrite(t, srv, http.MethodPost, "/api/settings/no-images", `{"noImages":true}`); rec.Code != http.StatusOK {
		t.Fatalf("开启应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	for _, path := range []string{"/", "/settings"} {
		rec := httptestGet(t, srv, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 应 200，实际 %d", path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `<html lang="zh-CN" class="no-images">`) {
			t.Fatalf("开启后 %s 的 <html> 应带 no-images class", path)
		}
	}
	_, html = getSettings(t, srv)
	if !strings.Contains(html, `data-pref="noImages" checked`) {
		t.Fatal("开启后设置页复选框应是 checked")
	}
	if !strings.Contains(html, "保存在服务端") {
		t.Fatal("设置页提示应说明无图模式存在服务端（与外观的本地存储区分开）")
	}
}
