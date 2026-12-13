package archive

import (
	"context"
	"errors"
	"fmt"
	"project-archive/internal/rclone"
)

func (s *Service) Delete(ctx context.Context, id string, confirmed bool) (DeleteResult, error) {
	r := DeleteResult{ID: id, Remote: s.Config.Remote, Stage: "review"}
	if !validID(id) {
		return r, failed("invalid_id", "ID arsip tidak valid")
	}
	if !confirmed {
		return r, failed("confirmation_required", "penghapusan arsip memerlukan konfirmasi")
	}
	unlock, e := s.Config.lock()
	if e != nil {
		return r, e
	}
	defer unlock()
	info, e := s.Inspect(ctx, id)
	if e != nil {
		return r, e
	}
	r.Name = info.Name
	c := rclone.Client{Remote: s.Config.Remote}
	keys := []string{payloadName, manifestName}
	remaining := func() (map[string]bool, error) {
		items, e := c.Objects(ctx, id)
		if e != nil {
			return nil, remoteFailure(e)
		}
		m := map[string]bool{}
		for _, v := range items {
			switch v.Path {
			case id:
				if !v.IsDir {
					return nil, failed("remote_conflict", "ID bukan folder")
				}
			case id + "/" + payloadName, id + "/" + manifestName:
				if v.IsDir {
					return nil, failed("remote_conflict", "objek bukan file")
				}
				m[v.Path] = true
			default:
				return nil, failed("remote_conflict", "folder ID memuat objek lain; penghapusan ditolak")
			}
		}
		return m, nil
	}
	objects, e := remaining()
	if e != nil {
		return r, e
	}
	for _, k := range keys {
		key := id + "/" + k
		r.Stage = k
		if !objects[key] {
			continue
		}
		e = c.DeleteFile(ctx, key)
		if e != nil && !errors.Is(e, rclone.ErrFileMissing) {
			after, probe := remaining()
			if probe != nil || after[key] {
				return r, fmt.Errorf("gagal menghapus %s; ulangi project-archive delete %s: %w", k, id, remoteFailure(e))
			}
		}
		objects, e = remaining()
		if e != nil || objects[key] {
			return r, failed("delete_unconfirmed", fmt.Sprintf("penghapusan %s belum terkonfirmasi; periksa ID %s sebelum mengulang", k, id))
		}
	}
	r.Stage = "deleted"
	return r, nil
}
