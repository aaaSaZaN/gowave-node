package updater

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type geodataAsset struct {
	URL         string `json:"url"`
	File        string `json:"file"`
	minimumSize int64
}

// PrepareAssets publishes the panel's files for Xray's configuration check.
// The caller commits them after readiness or restores the previous files.
func PrepareAssets(ctx context.Context, dir string, geodata interface{}) (func(bool) error, error) {
	raw, err := json.Marshal(geodata)
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Assets []geodataAsset `json:"assets"`
	}
	if err = json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	if len(cfg.Assets) == 0 {
		return nil, nil
	}
	return installGeodata(ctx, dir, cfg.Assets)
}

func installGeodata(ctx context.Context, dir string, assets []geodataAsset) (_ func(bool) error, err error) {
	seen := make(map[string]bool, len(assets))
	for _, asset := range assets {
		name := asset.File
		if name == ".dat" || !strings.HasSuffix(name, ".dat") || strings.ContainsAny(name, "/\\\x00") {
			return nil, fmt.Errorf("geodata asset must be a plain .dat filename: %q", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate geodata asset: %q", name)
		}
		seen[name] = true
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	unlock, err := LockTarget(filepath.Join(dir, "geodata"))
	if err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(dir, ".geodata-*")
	if err != nil {
		unlock()
		return nil, err
	}
	previous := filepath.Join(stage, "previous")
	backups := make(map[string]string, len(assets))
	var installed []string
	finish := func(commit bool) error {
		defer unlock()
		if !commit {
			var restoreErr error
			for _, target := range installed {
				if backup := backups[target]; backup != "" {
					restoreErr = errors.Join(restoreErr, os.Rename(backup, target))
				} else {
					restoreErr = errors.Join(restoreErr, os.Remove(target))
				}
			}
			if restoreErr != nil {
				return fmt.Errorf("restore geodata from %s: %w", previous, restoreErr)
			}
		}
		return os.RemoveAll(stage)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, finish(false))
		}
	}()
	if err := os.Mkdir(previous, 0700); err != nil {
		return nil, err
	}
	for _, asset := range assets {
		if err := stageGeodata(ctx, filepath.Join(stage, asset.File), asset); err != nil {
			return nil, fmt.Errorf("download geodata %s: %w", asset.File, err)
		}
		target := filepath.Join(dir, asset.File)
		backup := filepath.Join(previous, asset.File)
		if err := backupGeodata(target, backup); err == nil {
			backups[target] = backup
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("back up geodata %s: %w", asset.File, err)
		}
	}
	for _, asset := range assets {
		target := filepath.Join(dir, asset.File)
		if err := os.Rename(filepath.Join(stage, asset.File), target); err != nil {
			return nil, err
		}
		installed = append(installed, target)
	}
	return finish, nil
}

func backupGeodata(target, backup string) error {
	info, err := os.Lstat(target)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(target)
		if err != nil {
			return err
		}
		return os.Symlink(link, backup)
	}
	if !info.Mode().IsRegular() {
		return errors.New("geodata target is not a regular file")
	}
	if err := os.Link(target, backup); err == nil {
		return nil
	}
	if err := CopyFile(target, backup); err != nil {
		return err
	}
	return os.Chmod(backup, info.Mode().Perm())
}

func stageGeodata(ctx context.Context, target string, asset geodataAsset) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, err := fetchArtifact(ctx, asset.URL, MaxArtifactSize)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	wire := &io.LimitedReader{R: res.Body, N: MaxArtifactSize + 1}
	buffer := bufio.NewReader(wire)
	header, _ := buffer.Peek(2)
	var reader io.Reader = buffer
	if (len(header) == 2 && header[0] == 0x1f && header[1] == 0x8b) ||
		(!res.Uncompressed && strings.HasSuffix(res.Request.URL.Path, ".gz")) {
		gz, err := gzip.NewReader(buffer)
		if err != nil {
			return err
		}
		defer gz.Close()
		reader = gz
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	size, err := io.Copy(out, io.LimitReader(reader, MaxArtifactSize+1))
	if err = errors.Join(err, out.Chmod(0644), out.Close()); err != nil {
		return err
	}
	if size <= asset.minimumSize || size > MaxArtifactSize || wire.N == 0 {
		return errors.New("invalid geodata size")
	}
	return nil
}
