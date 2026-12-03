package cli

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/gridcell/huck/internal/config"
	"github.com/gridcell/huck/internal/server"
)

func TestDeployStreamNormalizesAssets(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "seed", "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "seed", "a.txt"), []byte("a"), 0o644)
	os.WriteFile(filepath.Join(dir, "seed", "sub", "b.txt"), []byte("b"), 0o644)
	os.WriteFile(filepath.Join(dir, "app.db"), []byte("db"), 0o644)

	sp := &config.Spec{App: "x", Env: "prod", Assets: []config.Asset{
		{Src: "seed/", Dest: "static/"},     // dir -> static/
		{Src: "app.db"},                     // file -> volume root, same name
		{Src: "app.db", Dest: "db/main.db"}, // file -> db/, renamed
		{Src: "app.db", Dest: "/backups/"},  // file -> backups/, same name
	}}
	req := &server.DeployRequest{Spec: sp, Release: "20260101000000"}
	var buf bytes.Buffer
	if err := writeDeployStream(&buf, dir, req); err != nil {
		t.Fatal(err)
	}

	tr := tar.NewReader(&buf)
	var names []string
	var got server.DeployRequest
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == "request.json" {
			json.NewDecoder(tr).Decode(&got)
			continue
		}
		names = append(names, h.Name)
	}
	sort.Strings(names)
	want := []string{"assets/0/a.txt", "assets/0/sub/b.txt", "assets/1/app.db", "assets/2/main.db", "assets/3/app.db"}
	if len(names) != len(want) {
		t.Fatalf("entries = %v", names)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Errorf("entry %d = %s, want %s", i, names[i], want[i])
		}
	}
	dests := []string{"static", "", "db", "backups"}
	for i, d := range dests {
		if got.Spec.Assets[i].Dest != d {
			t.Errorf("asset %d dest = %q, want %q", i, got.Spec.Assets[i].Dest, d)
		}
	}
	if !got.Spec.Assets[0].IsDir {
		t.Error("asset 0 should be a dir")
	}
}
