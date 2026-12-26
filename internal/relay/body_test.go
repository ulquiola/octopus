package relay

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNewStoredBodyKeepsSmallRaw(t *testing.T) {
	body := newStoredBody("hello")
	if body.raw != "hello" || body.size != 5 || body.truncated || body.compressed != nil {
		t.Fatalf("body = %+v", body)
	}
}

func TestNewStoredBodyTruncatesUTF8(t *testing.T) {
	raw := strings.Repeat("中", logBodyMaxBytes/3+10)
	body := newStoredBody(raw)
	if body.size != len(raw) || !body.truncated {
		t.Fatalf("size = %d, truncated = %v", body.size, body.truncated)
	}
	if len(body.raw) > logBodyMaxBytes {
		t.Fatalf("stored %d bytes, want <= %d", len(body.raw), logBodyMaxBytes)
	}
	if !utf8.ValidString(body.raw) {
		t.Fatal("truncated body is not valid UTF-8")
	}
}

func TestCompactStoredBodyCompresses(t *testing.T) {
	raw := strings.Repeat("a", 1<<20)
	body := compactStoredBody(newStoredBody(raw))
	if body.raw != "" || len(body.compressed) == 0 {
		t.Fatalf("body was not compressed: raw=%d compressed=%d", len(body.raw), len(body.compressed))
	}
	if body.truncated || body.size != len(raw) {
		t.Fatalf("size = %d, truncated = %v", body.size, body.truncated)
	}
	if got := decodeStoredBody(body); got != raw {
		t.Fatalf("decoded length = %d, want %d", len(got), len(raw))
	}
}

func TestCompactStoredBodyFallsBackForIncompressible(t *testing.T) {
	raw := make([]byte, 2<<20)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	body := compactStoredBody(newStoredBody(string(raw)))
	if body.compressed != nil {
		t.Fatal("incompressible body should not be stored compressed")
	}
	if !body.truncated || body.size != len(raw) {
		t.Fatalf("size = %d, truncated = %v", body.size, body.truncated)
	}
	if len(body.raw) > logBodyFallbackBytes {
		t.Fatalf("fallback kept %d bytes, want <= %d", len(body.raw), logBodyFallbackBytes)
	}
}

func TestCompactStoredBodyKeepsRawWhenCompressionDoesNotHelp(t *testing.T) {
	raw := make([]byte, 70*1024)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	body := compactStoredBody(newStoredBody(string(raw)))
	if body.raw != string(raw) || body.compressed != nil {
		t.Fatalf("body should stay raw: raw=%d compressed=%d", len(body.raw), len(body.compressed))
	}
}

// TestCompactStoredBodyCompressedCapacityIsTight 确保 compressed 只保留压缩内容本身:
// 压缩结果较大时 bytes.Buffer 的扩容余量可观, 直接保留 buf.Bytes() 会让驻留内存远超压缩内容。
func TestCompactStoredBodyCompressedCapacityIsTight(t *testing.T) {
	raw := string(pseudoRandomBytes(700*1024)) + strings.Repeat("a", 64*1024)
	body := compactStoredBody(newStoredBody(raw))
	if body.raw != "" || len(body.compressed) == 0 {
		t.Fatalf("body was not compressed: raw=%d compressed=%d", len(body.raw), len(body.compressed))
	}
	size := len(body.compressed)
	if size <= logBodyMaxCompressed/2 || size > logBodyMaxCompressed {
		t.Fatalf("compressed size = %d, want in (%d, %d] to exercise buffer slack", size, logBodyMaxCompressed/2, logBodyMaxCompressed)
	}
	if capacity := cap(body.compressed); capacity > size+size/4 {
		t.Fatalf("compressed capacity = %d, payload = %d, want <= %d", capacity, size, size+size/4)
	}
	if got := decodeStoredBody(body); got != raw {
		t.Fatalf("decoded length = %d, want %d", len(got), len(raw))
	}
}

func TestDecodeStoredBodyRejectsCorruptGzip(t *testing.T) {
	if got := decodeStoredBody(storedBody{compressed: []byte("not-gzip")}); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

// pseudoRandomBytes 用固定种子的线性同余发生器生成不可压缩的确定字节, 保证测试可复现。
func pseudoRandomBytes(n int) []byte {
	state := uint32(1)
	out := make([]byte, n)
	for i := range out {
		state = state*1664525 + 1013904223
		out[i] = byte(state >> 24)
	}
	return out
}

// gzipText 压缩一段文本, 用于直接构造 storedBody, 绕过 compactStoredBody 的压缩上限。
func gzipText(t *testing.T, text string) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestDecodeStoredBodyRejectsTruncatedGzip 确保截断的 gzip 流返回空串而不是部分内容: 头部截断和解压中途截断都不例外。
func TestDecodeStoredBodyRejectsTruncatedGzip(t *testing.T) {
	raw := strings.Repeat("a", 1<<20)
	body := compactStoredBody(newStoredBody(raw))
	size := len(body.compressed)
	// 前 10 个字节是 gzip 头部, 末尾 8 个字节是 CRC 和长度脚注。
	cuts := []int{1, 2, 10, size / 2, size - 9, size - 8, size - 1}
	for _, cut := range cuts {
		if got := decodeStoredBody(storedBody{compressed: body.compressed[:cut]}); got != "" {
			t.Errorf("cut %d: decoded %d bytes, want empty", cut, len(got))
		}
	}
	if got := decodeStoredBody(body); got != raw {
		t.Fatalf("intact stream: decoded %d bytes, want %d", len(got), len(raw))
	}
}

// TestDecodeStoredBodyRejectsMidStreamCorruption 确保头部合法但正文损坏的 gzip 流不会 panic, 也不会返回与原文不同的内容。
func TestDecodeStoredBodyRejectsMidStreamCorruption(t *testing.T) {
	raw := strings.Repeat("a", 1<<20)
	body := compactStoredBody(newStoredBody(raw))
	for _, offset := range []int{len(body.compressed) / 4, len(body.compressed) / 2} {
		corrupt := bytes.Clone(body.compressed)
		corrupt[offset] ^= 0xff
		got := decodeStoredBody(storedBody{compressed: corrupt})
		if got != "" && got != raw {
			t.Errorf("offset %d: corrupted stream decoded to %d unexpected bytes", offset, len(got))
		}
	}
}

// TestDecodeStoredBodyLimitsDecompressedSize 确保解压输出受原始上限约束: 恰好 4MB 的正文完整返回, 多一个字节即拒绝。
func TestDecodeStoredBodyLimitsDecompressedSize(t *testing.T) {
	cases := []struct {
		size int // 压缩前的字节数
		want int // 期望解出的字节数, 0 表示拒绝
	}{
		{logBodyMaxBytes, logBodyMaxBytes},
		{logBodyMaxBytes + 1, 0},
		{5 * logBodyMaxBytes, 0},
	}
	for _, tc := range cases {
		compressed := gzipText(t, strings.Repeat("a", tc.size))
		if got := decodeStoredBody(storedBody{compressed: compressed}); len(got) != tc.want {
			t.Errorf("decompressed %d bytes: got %d, want %d", tc.size, len(got), tc.want)
		}
	}
}

// TestDecodeStoredBodyStopsReadingAtLimit 确保拒绝超大载荷时读取在上限附近停止。
// 去掉 io.LimitReader 后返回值不变(末尾的长度检查仍会拒绝), 只有分配量会暴露问题;
// 以同一进程内“拒绝 20MB / 接受 4MB”的分配量比值断言, 不依赖具体分配器和 -race 下的绝对数值。
func TestDecodeStoredBodyStopsReadingAtLimit(t *testing.T) {
	allocated := func(compressed []byte) uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		decodeStoredBody(storedBody{compressed: compressed})
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	accepted := allocated(gzipText(t, strings.Repeat("a", logBodyMaxBytes)))
	rejected := allocated(gzipText(t, strings.Repeat("a", 5*logBodyMaxBytes)))
	if rejected > 2*accepted {
		t.Errorf("rejecting %d bytes allocated %d, want at most twice the %d allocated for accepting %d bytes",
			5*logBodyMaxBytes, rejected, accepted, logBodyMaxBytes)
	}
}

// TestCompactStoredBodyFallbackKeepsOriginalSize 覆盖“先按 4MB 截断, 压缩后仍超上限”的组合路径:
// 退化为 64KB 原文前缀后, size 仍记录原始字节数, truncated 保持为 true, 保留的内容与原文开头逐字节一致。
func TestCompactStoredBodyFallbackKeepsOriginalSize(t *testing.T) {
	// 可打印 ASCII 是合法 UTF-8, 压缩后仍明显超过 1MB 上限。
	source := pseudoRandomBytes(logBodyMaxBytes + 100)
	for i := range source {
		source[i] = ' ' + source[i]%95
	}
	raw := string(source)

	body := newStoredBody(raw)
	if !body.truncated || body.size != len(raw) || len(body.raw) != logBodyMaxBytes {
		t.Fatalf("after newStoredBody: size = %d, truncated = %v, raw = %d", body.size, body.truncated, len(body.raw))
	}

	body = compactStoredBody(body)
	if body.compressed != nil || len(body.raw) != logBodyFallbackBytes {
		t.Fatalf("after compact: compressed = %d, raw = %d, want raw %d", len(body.compressed), len(body.raw), logBodyFallbackBytes)
	}
	if !body.truncated || body.size != len(raw) {
		t.Fatalf("after fallback: size = %d, want %d, truncated = %v", body.size, len(raw), body.truncated)
	}
	if body.raw != raw[:logBodyFallbackBytes] {
		t.Fatal("fallback must keep the exact original prefix")
	}
}

// TestCompactStoredBodyThreshold 确保低于压缩阈值的正文(含空正文)原样保留且标记不变, 恰好达到阈值才会压缩。
func TestCompactStoredBodyThreshold(t *testing.T) {
	empty := compactStoredBody(storedBody{})
	if empty.raw != "" || empty.compressed != nil || empty.size != 0 || empty.truncated {
		t.Fatalf("empty body = %+v", empty)
	}

	small := strings.Repeat("a", logBodyCompressThreshold-1)
	body := compactStoredBody(newStoredBody(small))
	if body.raw != small || body.compressed != nil || body.size != len(small) || body.truncated {
		t.Fatalf("small body: raw = %d, compressed = %d, size = %d, truncated = %v", len(body.raw), len(body.compressed), body.size, body.truncated)
	}

	edge := strings.Repeat("a", logBodyCompressThreshold)
	body = compactStoredBody(newStoredBody(edge))
	if body.raw != "" || body.compressed == nil || body.size != len(edge) || body.truncated {
		t.Fatalf("threshold body: raw = %d, compressed = %d, size = %d, truncated = %v", len(body.raw), len(body.compressed), body.size, body.truncated)
	}
}
