package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"project-archive/internal/rclone"
	"project-archive/internal/snapshot"
)

func (s *Service) ImportLegacy(ctx context.Context, root, legacyID string) (ImportResult, error) {
	result := ImportResult{Items: []ImportItem{}}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	legacy, err := openLegacy(root)
	if err != nil {
		return result, err
	}
	defer legacy.close()

	ids, err := legacy.ids(legacyID)
	if err != nil || len(ids) == 0 {
		return result, err
	}
	if err := s.Config.workspaceOutside(legacy.path); err != nil {
		return result, failed("workspace_unavailable", err.Error())
	}
	if s.Config.Remote == "" {
		return result, failed("remote_unavailable", "remote belum dikonfigurasi")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	unlock, err := s.Config.lock()
	if err != nil {
		return result, err
	}
	defer unlock()

	result.Items = make([]ImportItem, 0, len(ids))
	var firstErr error
	var failures int
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		item, err := s.importLegacyItem(ctx, legacy, id)
		if err != nil {
			item.Reason = err.Error()
			failures++
			if firstErr == nil {
				firstErr = fmt.Errorf("item legacy %q: %w", id, err)
			}
		}
		result.Items = append(result.Items, item)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if legacyID != "" {
		return result, firstErr
	}
	if failures > 0 {
		return result, failed("import_failed", fmt.Sprintf("%d dari %d item legacy gagal diimpor", failures, len(ids)))
	}
	return result, nil
}

func (s *Service) importLegacyItem(ctx context.Context, legacy *legacyReader, legacyID string) (ImportItem, error) {
	item := ImportItem{LegacyID: legacyID, Status: "invalid_legacy"}
	sourceRel, archivedAt, err := legacy.item(legacyID)
	if err != nil {
		return item, err
	}
	identity := sha256.Sum256([]byte("project-archive-legacy-v1\x00" + legacyID + "\x00" + sourceRel + "\x00" + archivedAt))
	item.ID, item.Status = hex.EncodeToString(identity[:16]), "failed"
	source := filepath.Join(legacy.path, "items", legacyID)
	m := Manifest{ID: item.ID, LegacyID: legacyID, LegacyArchivedAt: archivedAt, ArchivedAt: archivedAt}

	info, found, err := s.lookup(ctx, item.ID)
	if err != nil {
		return item, err
	}
	if found {
		if info.SourceRel != sourceRel || info.LegacyID != legacyID || info.LegacyArchivedAt != archivedAt || info.ArchivedAt != archivedAt {
			return item, failed("remote_conflict", "pemetaan manifest remote berbeda dari item legacy; tidak ditimpa")
		}
		if !info.Ready {
			return item, failed("remote_conflict", "manifest legacy sudah ada, tetapi payload hilang atau ukurannya berbeda; tidak ditimpa")
		}
		client := rclone.Client{Remote: s.Config.Remote}
		if err := verifyRemotePayload(ctx, client, info.Manifest, ArchiveOptions{}); err != nil {
			return item, err
		}
		after, exists, err := s.lookup(ctx, item.ID)
		if err != nil {
			return item, err
		}
		if !exists || !after.Ready || !equalPublishManifest(info.Manifest, after.Manifest) {
			return item, failed("remote_conflict", "arsip remote berubah saat diverifikasi")
		}
		if err := ctx.Err(); err != nil {
			return item, err
		}
		if err := s.cleanImportedRun(source, info.Manifest); err != nil {
			return item, err
		}
		item.Status = "already_imported"
		return item, nil
	}

	tree, err := snapshot.ScanLegacy(ctx, source, legacy.itemsFD, legacyID, filepath.Join(s.Config.ProjectsRoot, filepath.FromSlash(sourceRel)), s.Config.Exclusions, s.Config.AlwaysKeep)
	if err != nil {
		return item, err
	}
	p := s.policyPlan()
	p.Source, p.SourceRel = source, sourceRel
	p.applyTree(tree)
	published, err := s.publish(ctx, p, tree, ArchiveOptions{KeepSource: true}, m)
	if err != nil {
		item.RetryPath = published.RetryPath
		return item, err
	}
	item.Status = "imported"
	return item, nil
}

func (s *Service) cleanImportedRun(source string, m Manifest) error {
	work, err := openWorkDir(s.Config.WorkDir)
	if err != nil {
		return err
	}
	defer work.Close()
	name := "run-" + m.ID
	dir, err := openRunDir(work, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	receipt, err := readRunReceipt(dir, m.ID)
	if err != nil {
		return err
	}
	if receipt.Source != source || receipt.Remote != s.Config.Remote || !equalPublishManifest(receipt.Manifest, m) {
		return nil
	}
	if err := removeRun(work, dir, name); err != nil {
		return failed("workspace_cleanup_failed", fmt.Sprintf("arsip %s terverifikasi, tetapi direktori run %q tidak dapat dibersihkan: %v", m.ID, filepath.Join(s.Config.WorkDir, name), err))
	}
	return nil
}
