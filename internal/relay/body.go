package relay

import (
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/log"
)

const (
	logBodyCompressThreshold = 64 * 1024       // 低于该值不压缩。
	logBodyMaxBytes          = 4 * 1024 * 1024 // 原始内容保留上限。
	logBodyMaxCompressed     = 1024 * 1024     // 压缩内容保留上限。
	logBodyFallbackBytes     = 64 * 1024       // 压缩后仍过大时保留的原文前缀。
)

// storedBody 保存日志请求体或响应体; raw 与 compressed 只有一个非空。
type storedBody struct {
	raw        string // 未压缩内容; 压缩后为空。
	compressed []byte // gzip 内容; 未压缩时为 nil。
	size       int    // 原始字节数, 供界面展示。
	truncated  bool   // 保存的内容是否小于原始内容。
}

// newStoredBody 按原始上限截断日志正文, 并记录原始大小。
func newStoredBody(raw string) storedBody {
	body := storedBody{size: len(raw)}
	if len(raw) <= logBodyMaxBytes {
		body.raw = raw
		return body
	}
	body.raw = truncateUTF8(raw, logBodyMaxBytes)
	body.truncated = true
	return body
}

// compactStoredBody 在锁外压缩正文; 压缩无收益时保留原文, 超过压缩上限时只保留原文前缀。
func compactStoredBody(body storedBody) storedBody {
	if body.raw == "" || len(body.raw) < logBodyCompressThreshold {
		return body
	}
	var buf bytes.Buffer
	writer, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return body
	}
	if _, err := writer.Write([]byte(body.raw)); err != nil {
		_ = writer.Close()
		return body
	}
	if err := writer.Close(); err != nil {
		return body
	}
	if buf.Len() > logBodyMaxCompressed {
		body.raw = truncateUTF8(body.raw, logBodyFallbackBytes)
		body.compressed = nil
		body.truncated = true
		return body
	}
	if buf.Len() >= len(body.raw) {
		return body
	}
	// 按实际大小复制, 不把 bytes.Buffer 的扩容余量一并驻留。
	body.compressed = bytes.Clone(buf.Bytes())
	body.raw = ""
	return body
}

// decodeStoredBody 返回日志正文; 解压失败或内容超限时返回空串。
func decodeStoredBody(body storedBody) string {
	if body.raw != "" {
		return body.raw
	}
	if len(body.compressed) == 0 {
		return ""
	}
	reader, err := gzip.NewReader(bytes.NewReader(body.compressed))
	if err != nil {
		log.Warnf("decode stored log body: %v", err)
		return ""
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, logBodyMaxBytes+1))
	if err != nil {
		log.Warnf("read stored log body: %v", err)
		return ""
	}
	if len(data) > logBodyMaxBytes {
		log.Warnf("stored log body exceeds %d bytes", logBodyMaxBytes)
		return ""
	}
	return string(data)
}

// truncateUTF8 在 rune 边界截断字符串, 并复制截断结果以释放尾部内存。
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.Clone(s[:cut])
}
