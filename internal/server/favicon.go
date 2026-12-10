package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tt22yui/zfeed/internal/feed"
)

// favicon 相关常量（PLAN §5.3）。
const (
	// iconMaxBytes 是图标文件大小上限 256KB。图标本来就该是几 KB 到几十 KB，
	// 给到 256KB 已经足够宽松，再大多半是有人把首页图当图标声明了。
	iconMaxBytes = 256 << 10

	// iconPageMaxBytes 是首页 HTML 的读取上限。只为找几个 <link> 标签，
	// 1MB 的头部足够覆盖任何正常页面。
	iconPageMaxBytes = 1 << 20

	// iconFetchTimeout 是「抓首页 + 抓图标」两次请求的总预算。
	iconFetchTimeout = outboundTimeout + 5*time.Second

	// iconCacheMaxAge 是 /api/icons/{id} 的浏览器缓存时长（7 天）。
	// 图标一年也不会变一次，且文件名里带 feedID 不会指错。
	iconCacheMaxAge = 604800

	// iconPublicPrefix 是 feeds.icon_url 里写的同源路径前缀，
	// 与下面的路由 `GET /api/icons/{feedId}` 必须一致。
	iconPublicPrefix = "/api/icons/"
)

// iconMediaTypes 是唯一接受的图标类型（PLAN §5.3 的硬约束）。
//
// image/svg+xml **刻意不在表里**：SVG 可以内联 <script>，同源返回一个 SVG
// 等于给自己开一个 XSS 口子（CSP 的 img-src 'self' 又刚好放行它）。
// 代价只是少数站点没有图标可用，前端会回落到首字母色块。
var iconMediaTypes = map[string]bool{
	"image/png":                true,
	"image/x-icon":             true,
	"image/vnd.microsoft.icon": true,
	"image/jpeg":               true,
	"image/webp":               true,
	"image/gif":                true,
}

// 各图片格式的魔数。判定类型一律以文件头为准（见 iconMediaType）。
var (
	pngMagic  = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	gifMagic8 = []byte("GIF87a")
	gifMagic9 = []byte("GIF89a")
	riffMagic = []byte("RIFF")
	webpMagic = []byte("WEBP")
)

// iconMediaType 按文件头魔数判定图标类型，不在白名单里一律返回空串。
//
// 为什么以字节为准而不是 Content-Type：很多站点的 .ico 被标成
// application/octet-stream 甚至 text/plain，只看 header 会把正常的图标全丢掉；
// 反过来 header 声称 image/png 而内容是脚本的情况下，魔数校验照样拦得住。
// 调用方仍然可以先看 header 做一次「声明是 SVG 直接拒」的快速判定。
func iconMediaType(b []byte) string {
	switch {
	case len(b) >= len(pngMagic) && bytes.Equal(b[:len(pngMagic)], pngMagic):
		return "image/png"
	case len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return "image/jpeg"
	case len(b) >= 6 && (bytes.Equal(b[:6], gifMagic8) || bytes.Equal(b[:6], gifMagic9)):
		return "image/gif"
	case len(b) >= 12 && bytes.Equal(b[:4], riffMagic) && bytes.Equal(b[8:12], webpMagic):
		return "image/webp"
	case len(b) >= 4 && b[0] == 0x00 && b[1] == 0x00 && b[2] == 0x01 && b[3] == 0x00:
		// ICO 文件头：reserved=0, type=1(icon), count>0。
		return "image/x-icon"
	case len(b) >= 4 && b[0] == 0x00 && b[1] == 0x00 && b[2] == 0x02 && b[3] == 0x00:
		// CUR（光标）与 ICO 结构相同，有些站点直接拿它当图标；按 ico 处理。
		return "image/x-icon"
	default:
		return ""
	}
}

// iconsDir 是图标落盘目录：{DataDir}/icons（不硬编码 /data，跟 config 走）。
func (s *Server) iconsDir() string {
	return filepath.Join(s.cfg.DataDir, "icons")
}

// iconPath 是某个源的图标文件路径。文件名只用 feedID 数字，天然没有路径穿越。
func (s *Server) iconPath(feedID int64) string {
	return filepath.Join(s.iconsDir(), strconv.FormatInt(feedID, 10))
}

// iconPublicURL 是该源图标对外的同源地址（写进 feeds.icon_url）。
func iconPublicURL(feedID int64) string {
	return iconPublicPrefix + strconv.FormatInt(feedID, 10)
}

// ensureFavicon 尝试为订阅源抓取并缓存 favicon，返回写入 feeds.icon_url 的值。
//
// 三条约定：
//  1. **失败静默**：返回空串、只记 Debug/Warn 日志。抓不到图标不是错误，
//     前端会回落到首字母色块（PLAN §5.3），绝不能因此让「加源 / 刷新」失败。
//  2. 候选顺序：页面里声明的 `<link rel="icon">` / `apple-touch-icon` 按文档顺序，
//     最后才是站点根目录的 `/favicon.ico`。
//  3. 只在「还没有图标」时才调用（见 api.go 的调用点），不做每轮重抓——图标几乎
//     不会变，每次抓取都去拉一遍首页纯属浪费对方带宽。
func (s *Server) ensureFavicon(ctx context.Context, feedID int64, siteURL string) string {
	if feedID <= 0 {
		return ""
	}
	pageURL, err := parseWebURL(siteURL)
	if err != nil {
		s.log.Debug("站点地址不可用于抓图标，跳过", "feed", feedID, "site", siteURL, "err", err)
		return ""
	}

	ctx, cancel := context.WithTimeout(ctx, iconFetchTimeout)
	defer cancel()

	candidates := make([]string, 0, 4)
	page, err := s.fetch.Get(ctx, pageURL, acceptHTML, iconPageMaxBytes)
	if err != nil {
		// 首页抓不到很正常（403 / 需要 JS / 站点把首页重定向到别处），
		// 继续走 /favicon.ico 那条回落路径。
		s.log.Debug("读取站点首页失败，尝试 /favicon.ico", "feed", feedID, "err", err)
	} else {
		base := strings.TrimSpace(page.FinalURL)
		if base == "" {
			base = pageURL.String()
		}
		candidates = append(candidates, feed.IconLinks(string(page.Body), base)...)
	}
	if fallback := feed.FaviconFallbackURL(pageURL.String()); fallback != "" {
		candidates = append(candidates, fallback)
	}

	seen := make(map[string]bool, len(candidates))
	for _, raw := range candidates {
		if seen[raw] {
			continue
		}
		seen[raw] = true

		target, err := parseWebURL(raw)
		if err != nil {
			continue
		}
		mediaType, err := s.downloadIcon(ctx, feedID, target)
		if err != nil {
			s.log.Debug("图标候选不可用", "feed", feedID, "url", raw, "err", err)
			continue
		}
		public := iconPublicURL(feedID)
		if err := s.store.SetFeedIcon(ctx, feedID, public); err != nil {
			s.log.Warn("记录图标地址失败", "feed", feedID, "err", err)
			return ""
		}
		s.log.Info("图标已缓存", "feed", feedID, "type", mediaType, "source", raw)
		return public
	}
	return ""
}

// downloadIcon 下载并校验一个图标候选，通过则落盘到 /data/icons/{feedID}。
//
// 校验顺序：大小 → 声明的类型（拒 SVG）→ 文件头魔数（唯一权威）→ 落盘。
// 落盘先写 .tmp 再 rename，避免进程被杀时留下半个图标文件让接口返回破图。
func (s *Server) downloadIcon(ctx context.Context, feedID int64, target *url.URL) (string, error) {
	resp, err := s.fetch.Get(ctx, target, acceptIcon, iconMaxBytes)
	if err != nil {
		return "", err
	}
	if len(resp.Body) == 0 {
		return "", errors.New("图标内容为空")
	}
	if len(resp.Body) > iconMaxBytes {
		return "", fmt.Errorf("图标超过 %dKB", iconMaxBytes/1024)
	}

	// 声明类型只在「明显不该收」时才起作用：svg 必须显式拒掉并留下可读原因。
	declared := strings.ToLower(strings.TrimSpace(resp.MediaType))
	if declared == "image/svg+xml" {
		return "", errors.New("不接受 SVG 图标")
	}
	if declared != "" && declared != "application/octet-stream" && !iconMediaTypes[declared] {
		return "", fmt.Errorf("声明类型 %s 不在图标白名单内", declared)
	}

	mediaType := iconMediaType(resp.Body)
	if mediaType == "" {
		return "", errors.New("内容不是受支持的图片格式")
	}

	if err := os.MkdirAll(s.iconsDir(), 0o755); err != nil {
		return "", fmt.Errorf("创建图标目录失败: %w", err)
	}
	path := s.iconPath(feedID)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, resp.Body, 0o644); err != nil {
		return "", fmt.Errorf("写入图标失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("保存图标失败: %w", err)
	}
	return mediaType, nil
}

// removeIcon 删掉某个源的图标文件（删源时顺手清理）。
//
// 失败只记日志：文件残留不会造成错误行为，下次同 id 复用会被新图标覆盖。
func (s *Server) removeIcon(feedID int64) {
	if feedID <= 0 {
		return
	}
	if err := os.Remove(s.iconPath(feedID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.log.Debug("删除图标文件失败", "feed", feedID, "err", err)
	}
}

// handleIcon 返回本地缓存的 favicon（PLAN §6 `GET /api/icons/:feedId`）。
//
// 读不到就 404，让前端回落到首字母色块。Content-Type 按文件头魔数给，
// 不信任何库存元数据；Cache-Control 给 7 天，图标基本不变。
func (s *Server) handleIcon(w http.ResponseWriter, r *http.Request) {
	feedID := parseID(r.PathValue("feedId"))
	if feedID <= 0 {
		http.Error(w, "订阅源 id 不合法", http.StatusBadRequest)
		return
	}

	data, err := os.ReadFile(s.iconPath(feedID))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.log.Warn("读取图标文件失败", "feed", feedID, "err", err)
		}
		http.Error(w, "没有这个图标", http.StatusNotFound)
		return
	}

	mediaType := iconMediaType(data)
	if mediaType == "" {
		// 磁盘上的文件不是受支持的图片（历史脏数据 / 被外部写入）：
		// 当成没有处理，绝不按 octet-stream 把未知字节吐给浏览器。
		http.Error(w, "没有这个图标", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", iconCacheMaxAge))
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(data); err != nil {
		s.log.Debug("写出图标失败", "feed", feedID, "err", err)
	}
}
