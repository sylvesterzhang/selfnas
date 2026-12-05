package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 「让 App 去播」——这是 Infuse / VLC / nPlayer 能做到而浏览器做不到的根本原因：
// 它们自带 ffmpeg 解封装 + 自带音频解码器 + 系统级硬解，MKV/AC3/DTS/PGS 字幕全都能吃。
// 网页没法给浏览器装解码器，但可以**把文件 URL 交给这些 App**。
//
// 难点是认证：外部播放器不带我们的 cookie。所以发一条**短期签名直链**，
// 签名里绑住 路径 + 大小 + 过期时间，密钥是 config 里的 secret。
// 链接本身即凭证，谁拿到都能读到那个文件，所以有效期故意给得很短。

const linkTTL = 6 * time.Hour

func signPath(full string, size int64, exp int64) string {
	m := hmac.New(sha1.New, []byte(cfg.Secret))
	m.Write([]byte(full + "|" + strconv.FormatInt(size, 10) + "|" + strconv.FormatInt(exp, 10)))
	return hex.EncodeToString(m.Sum(nil))
}

// handleFSLink 生成一条给外部播放器用的短期签名直链。
// 返回相对路径，避免把客户端内部 Host 带到公网；浏览器需要绝对地址时再基于当前页面补全。
func handleFSLink(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	full, _, err := resolveFor(webUserOf(r), q.Get("root"), q.Get("path"))
	if err != nil {
		writeJSON(w, 403, "无权访问该路径", nil)
		return
	}
	st, err := os.Stat(full)
	if err != nil || st.IsDir() {
		writeJSON(w, 404, "文件不存在", nil)
		return
	}
	exp := time.Now().Add(linkTTL).Unix()
	sig := signPath(full, st.Size(), exp)
	// 只返回相对签名路径，不把客户端内部的 selfnas.local / 局域网 Host
	// 泄漏给浏览器或 iPhone。前端会根据当前页面地址补上实际公网 Relay 前缀。
	v := url.Values{}
	v.Set("p", hex.EncodeToString([]byte(full)))
	v.Set("s", strconv.FormatInt(st.Size(), 10))
	v.Set("e", strconv.FormatInt(exp, 10))
	v.Set("g", sig)
	signedPath := "/f?" + v.Encode()
	writeJSON(w, 0, "", map[string]any{
		"url":    signedPath,
		"path":   signedPath,
		"name":   filepath.Base(full),
		"size":   st.Size(),
		"expire": exp,
		"ttl":    int(linkTTL.Seconds()),
	})
}

// handleSignedFile 校验签名后直接把文件发出去。支持 Range —— 播放器拖进度全靠它。
func handleSignedFile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	phex := q.Get("p")
	raw, err := hex.DecodeString(phex)
	if err != nil || len(raw) == 0 {
		log.Printf("[直链] 拒绝 %s: 链接无效（p 解不开）", clientIP(r))
		http.Error(w, "链接无效", http.StatusForbidden)
		return
	}
	full := string(raw)
	size, _ := strconv.ParseInt(q.Get("s"), 10, 64)
	exp, _ := strconv.ParseInt(q.Get("e"), 10, 64)
	if exp == 0 || time.Now().Unix() > exp {
		log.Printf("[直链] 拒绝 %s %s: 链接已过期（e=%d）", clientIP(r), filepath.Base(full), exp)
		http.Error(w, "链接已过期", http.StatusForbidden)
		return
	}
	if !hmac.Equal([]byte(q.Get("g")), []byte(signPath(full, size, exp))) {
		log.Printf("[直链] 拒绝 %s %s: 签名不对", clientIP(r), filepath.Base(full))
		http.Error(w, "签名不对", http.StatusForbidden)
		return
	}
	// 签名只对「那一个路径 + 那一个大小」有效；文件被换掉就自动失效
	st, err := os.Stat(full)
	if err != nil || st.IsDir() || st.Size() != size {
		log.Printf("[直链] 拒绝 %s %s: 文件不在了或大小变了（want=%d）", clientIP(r), filepath.Base(full), size)
		http.Error(w, "文件不在了", http.StatusNotFound)
		return
	}
	// iOS 锁屏的 MediaSession artwork：系统媒体服务会自己去抓这个 URL，但它不带
	// 网页 cookie，/api/fs/cover 会被 401 挡掉，锁屏就只剩站点图标。
	// 复用这条已验签的直链，加 cover=1 把「音频流」换成「封面图」即可。
	// 签名绑的是同一个绝对路径 + 文件大小，换文件 / 过期照样失效。
	// 额外可带 w=<边长>（artwork 多尺寸，白名单见 coverSizes），只影响出图，
	// 不参与签名；非法值会被服务端收敛成默认 640。
	// placeholder=true：歌没内嵌封面时给一张通用专辑图，别让锁屏退回站点图标
	if q.Get("cover") == "1" {
		serveCoverFull(w, r, full, true)
		return
	}
	log_LinkUse(r, full)
	// 包一层探针：原来的访问日志只记「写了多少字节、耗时多少」，分不清
	// 「读到文件尾自然结束」和「播放器中途主动关连接」——投屏断流恰恰要分清这两者。
	probe := &streamProbe{ResponseWriter: w}
	started := time.Now()
	defer logStreamEnd(r, full, probe, size, started)
	// DLNA 渲染器靠这个头判断服务器是否支持 Range 分段拉取/拖动进度。
	// 和 dlnaPush 里 protocolInfo 的 DLNA.ORG_OP=01 必须一致：只改一边，
	// 电视仍可能按「不可 seek」处理，出现反复试探定位、播一会儿就停。
	// 对普通下载/播放器无害，所有签名直链统一加上。
	probe.Header().Set("contentFeatures.dlna.org", "DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000")
	probe.Header().Set("transferMode.dlna.org", "Streaming")
	// inline：Safari 打开时优先就地播放；播放器会直接读流，不看这个头
	probe.Header().Set("Content-Disposition", "inline; filename*=UTF-8''"+urlEscape(filepath.Base(full)))
	http.ServeFile(probe, r, full)
}

func log_LinkUse(r *http.Request, full string) {
	log.Printf("[直链] %s %s 取用 %s range=%q", clientIP(r), uaTag(r.UserAgent()),
		filepath.Base(full), r.Header.Get("Range"))
}

// streamProbe 观察 /f 直链的实际写出过程。标准访问日志只有一个总字节数，
// 回答不了「这次 Range 是读满了，还是播放器提前停读了」。包一层 ResponseWriter
// 就能同时拿到 Range 起止、期望字节、真实写出字节、以及 Write 是否报错。
//
// 注意：故意不实现 io.ReaderFrom —— 否则 http.ServeFile 会走 ReadFrom 快路径，
// 绕过我们的 Write，字节数和错误就都抓不到了。
type streamProbe struct {
	http.ResponseWriter
	status   int
	bytes    int64
	writeErr error
}

func (w *streamProbe) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *streamProbe) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	if err != nil {
		w.writeErr = err
	}
	return n, err
}

// Flush 透传底层的 Flusher，包一层不改变流式行为。
func (w *streamProbe) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// logStreamEnd 在请求收尾时打一条「流结束」诊断日志。how 的取值：
//
//	complete    写满了本次 Range 期望的字节（正常读到区间尾）
//	short       没写满且底层无写错误（多半是播放器自己停读 / 停播）
//	write-error 底层 Write 报错（客户端断开、连接重置等网络层问题）
func logStreamEnd(r *http.Request, full string, p *streamProbe, size int64, started time.Time) {
	if r.Method == http.MethodHead {
		return // HEAD 没有 body，写 0 字节是预期行为
	}
	rh := r.Header.Get("Range")
	start, end, ok := parseByteRange(rh, size)
	if !ok {
		start, end = 0, size-1
	}
	want := end - start + 1
	if want < 0 {
		want = 0
	}
	got := p.bytes
	how := "complete"
	if p.writeErr != nil {
		how = "write-error"
	} else if got < want {
		how = "short"
	}
	pct := 0.0
	if want > 0 {
		pct = float64(got) * 100 / float64(want)
	}
	log.Printf("[直链·流结束] %s %s %s range=%q span=%d-%d want=%dB got=%dB(%.1f%%) how=%s status=%d cost=%s err=%v",
		clientIP(r), uaTag(r.UserAgent()), filepath.Base(full), rh,
		start, end, want, got, pct, how, p.status,
		time.Since(started).Round(time.Millisecond), p.writeErr)
}

func urlEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteString("%")
			b.WriteString(strings.ToUpper(hex.EncodeToString([]byte{c})))
		}
	}
	return b.String()
}
