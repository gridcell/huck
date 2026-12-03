package server

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gridcell/huck/internal/config"
)

func spec(t *testing.T, yml string) *config.Spec {
	t.Helper()
	p := filepath.Join(t.TempDir(), "huck.yml")
	os.WriteFile(p, []byte(yml), 0o644)
	f, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := f.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	return sp
}

func TestRunArgs(t *testing.T) {
	sp := spec(t, "app: blog\nserver: x\ndomain: e.com\nport: 80\nvolumes:\n  data: /data\nresources:\n  memory: 256m\nrestart:\n  attempts: 3\n")
	args := strings.Join(runArgs(containerOpts{
		spec: sp, release: "r1", name: "blog-prod-r1", role: "web", envFile: "/x/app.env",
		image: "img:1", command: []string{"serve"}, resources: sp.Resources, detach: true,
	}), " ")
	for _, want := range []string{
		"run -d", "--name blog-prod-r1", "--network huck", "--network-alias blog-prod",
		"--label huck.role=web", "--env-file /x/app.env", "--restart on-failure:3",
		"--memory 256m", "-v blog-prod-data:/data", "img:1 serve",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %q in: %s", want, args)
		}
	}
}

func TestUntarRejectsTraversal(t *testing.T) {
	write := func(name string) *tar.Reader {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
		tw.Write([]byte("x"))
		tw.Close()
		return tar.NewReader(&buf)
	}
	for _, bad := range []string{"assets/../../etc/passwd", "assets//etc/passwd", "assets/a/../../x"} {
		if err := untar(write(bad), t.TempDir(), "assets/"); err == nil {
			t.Errorf("%s: expected error", bad)
		}
	}
	dir := t.TempDir()
	if err := untar(write("assets/0/ok.txt"), dir, "assets/"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "0", "ok.txt")); err != nil {
		t.Error(err)
	}
}

func TestParseSchedule(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 30, 0, 0, time.Local)
	cases := map[string]time.Time{
		"hourly":       time.Date(2026, 1, 1, 11, 0, 0, 0, time.Local),
		"daily":        time.Date(2026, 1, 2, 3, 0, 0, 0, time.Local),
		"weekly":       time.Date(2026, 1, 4, 3, 0, 0, 0, time.Local), // Sunday
		"*/15 * * * *": time.Date(2026, 1, 1, 10, 45, 0, 0, time.Local),
	}
	for in, want := range cases {
		s, err := ParseSchedule(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got := s.Next(base); !got.Equal(want) {
			t.Errorf("%s: next = %v, want %v", in, got, want)
		}
	}
	if _, err := ParseSchedule("sometimes"); err == nil {
		t.Error("expected error for bad schedule")
	}
}

func TestWriteEnvFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "env")
	if err := writeEnvFile(p, map[string]string{"B": "2", "A": "x=y"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if string(b) != "A=x=y\nB=2\n" {
		t.Errorf("got %q", b)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", fi.Mode().Perm())
	}
	if err := writeEnvFile(p, map[string]string{"K": "a\nb"}); err == nil {
		t.Error("expected error for newline")
	}
}

func TestReleaseID(t *testing.T) {
	if r := NewRelease(); !releaseRe.MatchString(r) {
		t.Errorf("bad release id %q", r)
	}
}
