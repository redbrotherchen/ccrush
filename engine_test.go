package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"ccrush/internal/crushapi"
)

func TestSplitHostPort(t *testing.T) {
	cases := []struct {
		raw      string
		wantHost string
		wantPort int
		wantOK   bool
	}{
		{"http://127.0.0.1:18089", "127.0.0.1", 18089, true},
		{"http://localhost:8090", "localhost", 8090, true},
		{"http://[::1]:9000", "::1", 9000, true},
		{"https://127.0.0.1:443/", "127.0.0.1", 443, true},
		{"http://127.0.0.1:18730?x=1", "127.0.0.1", 18730, true},
		{"http://127.0.0.1", "127.0.0.1", 80, true},
		{"", "", 0, false},
		{"http://127.0.0.1:abc", "", 0, false},
		{"http://127.0.0.1:0", "", 0, false},
		{"http://127.0.0.1:70000", "", 0, false},
	}
	for _, c := range cases {
		host, port, ok := splitHostPort(c.raw)
		if ok != c.wantOK {
			t.Errorf("splitHostPort(%q) ok=%v want %v", c.raw, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if host != c.wantHost || port != c.wantPort {
			t.Errorf("splitHostPort(%q) = %q,%d want %q,%d", c.raw, host, port, c.wantHost, c.wantPort)
		}
	}
}

// 退避必须单调不减，且首档要短——引擎起来只要 1 秒，等 60 秒才重试毫无意义。
func TestEngineBackoffFor(t *testing.T) {
	prev := time.Duration(0)
	for i := 1; i <= 10; i++ {
		d := engineBackoffFor(i)
		if d < prev {
			t.Errorf("第 %d 档退避 %s 比上一档 %s 短", i, d, prev)
		}
		prev = d
	}
	if first := engineBackoffFor(1); first != time.Second {
		t.Errorf("首档退避 = %s，期望 1s", first)
	}
	if engineBackoffFor(0) != time.Second {
		t.Errorf("第 0 档应退化为首档")
	}
	// 越界必须封顶而不是 panic
	if engineBackoffFor(999) != engineBackoff[len(engineBackoff)-1] {
		t.Errorf("越界未封顶")
	}
}

func TestCheckExec(t *testing.T) {
	dir := t.TempDir()

	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkExec(plain); err == nil {
		t.Error("没有执行权限的文件不应通过")
	}

	if err := os.Chmod(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkExec(plain); err != nil {
		t.Errorf("可执行文件被拒：%v", err)
	}

	if err := checkExec(dir); err == nil {
		t.Error("目录不应通过")
	}
	if err := checkExec(filepath.Join(dir, "nope")); err == nil {
		t.Error("不存在的路径不应通过")
	}
}

// resolveEngineBin 只认显式参数与同目录兄弟文件，**绝不回落到 PATH**：
// 开发机上 PATH 里也有一个 crush（systemd 在跑），回落到它会跟系统服务抢端口。
func TestResolveEngineBin(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "crush")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := resolveEngineBin(bin)
	if err != nil || got != bin {
		t.Fatalf("显式路径解析失败：got=%q err=%v", got, err)
	}

	if _, err := resolveEngineBin(filepath.Join(dir, "missing")); err == nil {
		t.Error("显式路径不存在时应当报错，而不是回落到 PATH")
	}
}

// engineOwnerEnv 标记是分辨「我们的引擎」与「别人的引擎」的唯一依据，
// 只有带标记的 pid 才能被接管或清理。
func TestHasEnvMarker(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "environ")

	body := "PATH=/usr/bin\x00" + engineOwnerEnv + "=1\x00HOME=/root\x00"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if !hasEnvMarker(path) {
		t.Error("带标记的 environ 没被识别")
	}

	if err := os.WriteFile(path, []byte("PATH=/usr/bin\x00HOME=/root\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if hasEnvMarker(path) {
		t.Error("没标记的 environ 被误判")
	}

	if hasEnvMarker(filepath.Join(dir, "missing")) {
		t.Error("读不到 environ 时应判为无标记")
	}
}

func TestLocalEngineAddr(t *testing.T) {
	cases := []struct {
		url    string
		wantOK bool
		port   int
	}{
		{"http://127.0.0.1:18089", true, 18089},
		{"http://localhost:18089", true, 18089},
		{"http://10.0.0.5:18089", false, 0},
		{"http://example.com:18089", false, 0},
	}
	for _, c := range cases {
		a := &app{crush: crushapi.New(c.url)}
		host, port, ok := a.localEngineAddr()
		if ok != c.wantOK {
			t.Errorf("localEngineAddr(%q) ok=%v want %v", c.url, ok, c.wantOK)
			continue
		}
		if ok && (port != c.port || host != "127.0.0.1") {
			t.Errorf("localEngineAddr(%q) = %q,%d", c.url, host, port)
		}
	}
}

func TestAtoiOrZero(t *testing.T) {
	if atoiOrZero("1234") != 1234 {
		t.Error("数字目录名解析失败")
	}
	for _, s := range []string{"", "abc", "12a", "1.5", "-3"} {
		if atoiOrZero(s) != 0 {
			t.Errorf("atoiOrZero(%q) 应为 0", s)
		}
	}
}

// probeHost 决定状态页探测打哪个地址。写死回环是踩过的坑：真机把 -bind
// 绑在具体网卡上时，loopback 没有监听，状态页会长期显示「未运行」。
func TestProbeHost(t *testing.T) {
	cases := []struct{ preferred, fallback, want string }{
		{"", "", "127.0.0.1"},
		{"0.0.0.0", "", "127.0.0.1"},
		{"::", "", "127.0.0.1"},
		{"[::]", "", "127.0.0.1"},
		{"172.16.130.54", "", "172.16.130.54"},
		{"127.0.0.1", "", "127.0.0.1"},
		{"", "0.0.0.0", "127.0.0.1"},
		{"", "10.1.2.3", "10.1.2.3"},
		{"10.0.0.1", "10.1.2.3", "10.0.0.1"},
		{" ::1 ", "", "::1"},
	}
	for _, c := range cases {
		if got := probeHost(c.preferred, c.fallback); got != c.want {
			t.Errorf("probeHost(%q,%q) = %q want %q", c.preferred, c.fallback, got, c.want)
		}
	}
}
