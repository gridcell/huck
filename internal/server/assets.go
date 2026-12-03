package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gridcell/huck/internal/config"
	"github.com/gridcell/huck/internal/state"
)

// The CLI normalizes every asset into a directory tree: the files under
// assets/<index>/ in the release directory are copied into <volume>/<dest>/.
//
// seed: copy files that do not exist yet. Existing files are never touched.
// sync: overwrite files every deploy. Files that would be overwritten are
// first archived into the backups directory.
//
// New files and directories get the owner of the volume root (or asset.owner).
const assetScript = `
set -e
O="${OWNER:-$(stat -c %u:%g /vol)}"
D="/vol"
for part in $(echo "$DEST" | tr / ' '); do
  D="$D/$part"
  [ -d "$D" ] || { mkdir "$D"; chown "$O" "$D"; }
done
cd /src
if [ "$MODE" = sync ]; then
  : > /tmp/list
  find . -type f | while read -r f; do
    if [ -e "$D/$f" ]; then echo "$DEST/${f#./}" | sed 's#^/##' >> /tmp/list; fi
  done
  if [ -s /tmp/list ]; then
    tar -czf "/backup/$BACKUP" -C /vol -T /tmp/list
    echo "backed up $(wc -l < /tmp/list) file(s) to $BACKUP"
  fi
fi
find . -mindepth 1 | while read -r f; do
  t="$D/${f#./}"
  if [ -d "$f" ]; then
    [ -d "$t" ] || { mkdir -p "$t"; chown "$O" "$t"; }
  elif [ "$MODE" = sync ] || [ ! -e "$t" ]; then
    cp -p "$f" "$t"
    chown "$O" "$t"
    echo "  copied ${t#/vol/}"
  else
    echo "  kept existing ${t#/vol/}"
  fi
done
`

func (s *Server) syncAssets(ctx context.Context, sp *config.Spec, release string) error {
	if len(sp.Assets) == 0 {
		return nil
	}
	bdir := s.backupDir(sp.App, sp.Env)
	if err := os.MkdirAll(bdir, 0o755); err != nil {
		return err
	}
	for i, a := range sp.Assets {
		src := filepath.Join(s.releaseDir(sp.App, sp.Env, release), "assets", fmt.Sprint(i))
		if _, err := os.Stat(src); err != nil {
			return fmt.Errorf("asset %s: files for release %s are missing on the server", a.Src, release)
		}
		s.logf("--> asset %s -> %s:/%s (%s)", a.Src, a.Volume, a.Dest, a.Mode)
		backup := fmt.Sprintf("asset-%s-%s-%d.tar.gz", a.Volume, release, i)
		if err := s.Docker.Run(ctx, "run", "--rm",
			"-v", volumeName(sp.App, sp.Env, a.Volume)+":/vol",
			"-v", src+":/src:ro",
			"-v", bdir+":/backup",
			"-e", "DEST="+strings.Trim(a.Dest, "/"),
			"-e", "MODE="+a.Mode,
			"-e", "OWNER="+a.Owner,
			"-e", "BACKUP="+backup,
			HelperImage, "sh", "-c", assetScript); err != nil {
			return fmt.Errorf("copy asset %s: %w", a.Src, err)
		}
		if fi, err := os.Stat(filepath.Join(bdir, backup)); err == nil {
			s.Store.AddBackup(&state.Backup{App: sp.App, Env: sp.Env, Volume: a.Volume, Reason: "asset-sync",
				File: backup, Size: fi.Size(), CreatedAt: time.Now()})
		}
	}
	return nil
}
