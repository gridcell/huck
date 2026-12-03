package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/robfig/cron/v3"

	"github.com/gridcell/huck/internal/config"
	"github.com/gridcell/huck/internal/state"
)

// Retention for backups huck takes on its own.
const (
	keepPreRestore = 3
	keepAssetSync  = 5
)

// BackupCreate archives volumes of an app environment. Empty volumes means
// the volumes listed in the backup config, or all volumes.
func (s *Server) BackupCreate(ctx context.Context, app, env string, volumes []string, reason string) error {
	lock, err := s.lock(app, env, "backup")
	if err != nil {
		return err
	}
	defer lock.Unlock()
	_, err = s.backup(ctx, app, env, volumes, reason)
	return err
}

// backup does the work of BackupCreate. The caller holds the lock.
func (s *Server) backup(ctx context.Context, app, env string, volumes []string, reason string) ([]*state.Backup, error) {
	e, err := s.mustEnv(app, env)
	if err != nil {
		return nil, err
	}
	sp := e.Spec
	bc := sp.Backup
	if bc == nil {
		bc = &config.Backup{Keep: 7, Consistency: "none"}
	}
	if len(volumes) == 0 {
		volumes = bc.Volumes
	}
	if len(volumes) == 0 {
		volumes = sortedKeys(sp.Volumes)
	}
	if len(volumes) == 0 {
		return nil, fmt.Errorf("%s-%s has no volumes to back up", app, env)
	}
	for _, v := range volumes {
		if _, ok := sp.Volumes[v]; !ok {
			return nil, fmt.Errorf("%s-%s has no volume %q", app, env, v)
		}
	}

	web, workers, err := s.containers(ctx, app, env)
	if err != nil {
		return nil, err
	}
	if len(bc.Before) > 0 && len(web) > 0 {
		s.logf("--> running backup.before in %s", web[0].Name)
		if err := s.Docker.Run(ctx, append([]string{"exec", web[0].Name}, bc.Before...)...); err != nil {
			return nil, fmt.Errorf("backup.before failed: %w", err)
		}
	}
	if bc.Consistency == "stop" {
		all := names(append(web, workers...))
		s.logf("--> stopping %s during backup", strings.Join(all, ", "))
		if err := s.Docker.Stop(ctx, 10, all...); err != nil {
			return nil, err
		}
		defer func() {
			for _, n := range all {
				s.Docker.Output(context.Background(), "start", n)
			}
		}()
	}

	bdir := s.backupDir(app, env)
	if err := os.MkdirAll(bdir, 0o755); err != nil {
		return nil, err
	}
	var out []*state.Backup
	for _, v := range volumes {
		file := fmt.Sprintf("%s-%s-%s.tar.gz", v, time.Now().UTC().Format("20060102-150405"), reason)
		s.logf("--> backing up volume %s to %s", v, file)
		if err := s.Docker.Run(ctx, "run", "--rm",
			"-v", volumeName(app, env, v)+":/vol:ro",
			"-v", bdir+":/backup",
			HelperImage, "tar", "-czf", "/backup/"+file, "-C", "/vol", "."); err != nil {
			return nil, err
		}
		fi, err := os.Stat(filepath.Join(bdir, file))
		if err != nil {
			return nil, err
		}
		b := &state.Backup{App: app, Env: env, Volume: v, Reason: reason, File: file, Size: fi.Size(), CreatedAt: time.Now()}
		if b.ID, err = s.Store.AddBackup(b); err != nil {
			return nil, err
		}
		if bc.S3 != nil {
			if err := s.upload(ctx, sp, b); err != nil {
				s.logf("warning: S3 upload failed (local copy kept): %v", err)
			}
		}
		s.logf("    backup #%d: %s (%s)", b.ID, file, humanSize(b.Size))
		out = append(out, b)
	}
	s.pruneBackups(ctx, sp)
	return out, nil
}

// BackupRestore replaces a volume's contents with a backup. It takes a backup
// of the current data first and stops the app while restoring.
func (s *Server) BackupRestore(ctx context.Context, app, env string, id int64) error {
	lock, err := s.lock(app, env, "restore")
	if err != nil {
		return err
	}
	defer lock.Unlock()
	b, err := s.Store.GetBackup(id)
	if err != nil {
		return err
	}
	if b.App != app || b.Env != env {
		return fmt.Errorf("backup %d belongs to %s-%s, not %s-%s", id, b.App, b.Env, app, env)
	}
	e, err := s.mustEnv(app, env)
	if err != nil {
		return err
	}
	local := filepath.Join(s.backupDir(app, env), b.File)
	if _, err := os.Stat(local); err != nil {
		if b.Remote == "" {
			return fmt.Errorf("backup file %s is missing", local)
		}
		if err := s.download(ctx, e.Spec, b, local); err != nil {
			return err
		}
	}

	s.logf("--> taking a backup of the current data first")
	if _, err := s.backup(ctx, app, env, []string{b.Volume}, "pre-restore"); err != nil {
		return fmt.Errorf("pre-restore backup failed, nothing was changed: %w", err)
	}
	web, workers, err := s.containers(ctx, app, env)
	if err != nil {
		return err
	}
	all := names(append(web, workers...))
	s.logf("--> stopping %s", strings.Join(all, ", "))
	if err := s.Docker.Stop(ctx, 10, all...); err != nil {
		return err
	}
	defer func() {
		s.logf("--> starting containers")
		for _, n := range all {
			s.Docker.Output(context.Background(), "start", n)
		}
	}()
	s.logf("--> restoring %s into volume %s", b.File, b.Volume)
	return s.Docker.Run(ctx, "run", "--rm",
		"-v", volumeName(app, env, b.Volume)+":/vol",
		"-v", s.backupDir(app, env)+":/backup:ro",
		HelperImage, "sh", "-c", `find /vol -mindepth 1 -delete && tar -xzf "/backup/$1" -C /vol`, "sh", b.File)
}

// BackupDue runs scheduled backups that are due. Called by the systemd timer.
func (s *Server) BackupDue(ctx context.Context) error {
	envs, err := s.Store.Envs("")
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range envs {
		bc := e.Spec.Backup
		if bc == nil || bc.Schedule == "" {
			continue
		}
		due, err := s.isDue(e.App, e.Env, bc.Schedule)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s-%s: %w", e.App, e.Env, err))
			continue
		}
		if !due {
			continue
		}
		s.logf("scheduled backup of %s-%s", e.App, e.Env)
		if err := s.BackupCreate(ctx, e.App, e.Env, nil, "scheduled"); err != nil {
			errs = append(errs, fmt.Errorf("%s-%s: %w", e.App, e.Env, err))
		}
	}
	return errors.Join(errs...)
}

// ParseSchedule accepts hourly, daily (03:00), weekly (Sunday 03:00) or a cron expression.
func ParseSchedule(s string) (cron.Schedule, error) {
	switch s {
	case "hourly":
		s = "0 * * * *"
	case "daily":
		s = "0 3 * * *"
	case "weekly":
		s = "0 3 * * 0"
	}
	return cron.ParseStandard(s)
}

func (s *Server) isDue(app, env, schedule string) (bool, error) {
	sched, err := ParseSchedule(schedule)
	if err != nil {
		return false, fmt.Errorf("bad backup schedule %q: %w", schedule, err)
	}
	list, err := s.Store.Backups(app, env, "", "scheduled")
	if err != nil {
		return false, err
	}
	if len(list) == 0 {
		return true, nil
	}
	return !sched.Next(list[0].CreatedAt).After(time.Now()), nil
}

// pruneBackups deletes old backups beyond each retention limit.
func (s *Server) pruneBackups(ctx context.Context, sp *config.Spec) {
	keep := 7
	if sp.Backup != nil {
		keep = sp.Backup.Keep
	}
	all, err := s.Store.Backups(sp.App, sp.Env, "", "")
	if err != nil {
		return
	}
	seen := map[string]int{}
	for _, b := range all {
		group, limit := "regular", keep
		switch b.Reason {
		case "pre-restore":
			group, limit = "pre-restore", keepPreRestore
		case "asset-sync":
			group, limit = "asset-sync", keepAssetSync
		}
		key := b.Volume + "/" + group
		seen[key]++
		if seen[key] <= limit {
			continue
		}
		os.Remove(filepath.Join(s.backupDir(sp.App, sp.Env), b.File))
		if b.Remote != "" && sp.Backup != nil && sp.Backup.S3 != nil {
			if c, bucket, err := s.s3(sp); err == nil {
				c.RemoveObject(ctx, bucket, b.Remote, minio.RemoveObjectOptions{})
			}
		}
		s.Store.DeleteBackup(b.ID)
	}
}

func (s *Server) s3(sp *config.Spec) (*minio.Client, string, error) {
	c := sp.Backup.S3
	secrets, err := s.readSecrets(sp.App, sp.Env)
	if err != nil {
		return nil, "", err
	}
	endpoint, secure := c.Endpoint, true
	if strings.HasPrefix(endpoint, "http://") {
		secure = false
	}
	endpoint = strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
	cl, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(secrets[c.AccessKeySecret], secrets[c.SecretKeySecret], ""),
		Secure: secure,
		Region: c.Region,
	})
	return cl, c.Bucket, err
}

func (s *Server) upload(ctx context.Context, sp *config.Spec, b *state.Backup) error {
	cl, bucket, err := s.s3(sp)
	if err != nil {
		return err
	}
	key := path.Join(sp.Backup.S3.Prefix, b.App, b.Env, b.File)
	s.logf("    uploading to s3://%s/%s", bucket, key)
	if _, err := cl.FPutObject(ctx, bucket, key, filepath.Join(s.backupDir(b.App, b.Env), b.File),
		minio.PutObjectOptions{ContentType: "application/gzip"}); err != nil {
		return err
	}
	b.Remote = key
	return s.Store.SetBackupRemote(b.ID, key)
}

func (s *Server) download(ctx context.Context, sp *config.Spec, b *state.Backup, dest string) error {
	if sp.Backup == nil || sp.Backup.S3 == nil {
		return fmt.Errorf("backup %d is only in S3, but S3 is no longer configured", b.ID)
	}
	cl, bucket, err := s.s3(sp)
	if err != nil {
		return err
	}
	s.logf("--> downloading s3://%s/%s", bucket, b.Remote)
	return cl.FGetObject(ctx, bucket, b.Remote, dest, minio.GetObjectOptions{})
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
