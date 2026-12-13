package archive

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"path/filepath"
	"project-archive/internal/snapshot"
	"slices"
	"time"
)

func randomID() string { var b [16]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func (s *Service) Archive(ctx context.Context, p PlanResult, o ArchiveOptions) (ArchiveResult, error) {
	r := ArchiveResult{Source: p.Source, Remote: s.Config.Remote, ArchiveStatus: "not_ready", SourceStatus: "kept"}
	if !o.KeepSource && !o.Confirmed {
		return r, failed("confirmation_required", "penghapusan memerlukan konfirmasi")
	}
	if o.ResumeID != "" && (!validID(o.ResumeID) || !o.KeepSource) {
		return r, failed("invalid_resume", "resume memerlukan ID valid dan --keep-source")
	}
	if len(p.Blockers) > 0 {
		return r, failed("blocked", p.Blockers[0])
	}
	if err := ctx.Err(); err != nil {
		return r, err
	}
	if o.recheckStale == nil {
		if err := s.recheckPlan(ctx, p); err != nil {
			return r, err
		}
	}
	unlock, err := s.Config.lock()
	if err != nil {
		return r, err
	}
	defer unlock()
	if o.recheckStale != nil {
		reviewErr := s.recheckPlan(ctx, p)
		if err := ctx.Err(); err != nil {
			return r, err
		}
		// A new untracked file can change both Git eligibility and the plan selection.
		if err := o.recheckStale(ctx, p.Source); err != nil {
			return r, err
		}
		if reviewErr != nil {
			return r, reviewErr
		}
	}
	id := o.ResumeID
	var tree *snapshot.Tree
	if id == "" {
		id = randomID()
		tree, err = snapshot.ScanWithPolicy(ctx, p.Source, s.Config.Exclusions, s.Config.AlwaysKeep, !o.KeepSource)
		if err != nil {
			return r, err
		}
		if tree.Dev != p.device || tree.Ino != p.inode || tree.SelectionDigest != p.selectionDigest || !slices.Equal(tree.Findings, p.Findings) || !slices.Equal(tree.Excluded, p.Excluded) {
			return r, failed("source_changed", "sumber berubah sejak review")
		}
	}
	m := Manifest{Version: 1, ID: id, Name: filepath.Base(p.SourceRel), SourceRel: p.SourceRel, ArchivedAt: time.Now().UTC().Format(time.RFC3339), Exclusions: p.Exclusions}
	r, err = s.publish(ctx, p, tree, o, m)
	if err != nil || o.KeepSource {
		return r, err
	}
	return s.removeSource(ctx, p, tree, r, o)
}

func (s *Service) recheckPlan(ctx context.Context, p PlanResult) error {
	review, err := s.Plan(ctx, p.Source)
	if err != nil {
		return err
	}
	if len(review.Blockers) > 0 {
		return failed("blocked", review.Blockers[0])
	}
	if p.Remote != review.Remote || p.SourceRel != review.SourceRel || p.device != review.device || p.inode != review.inode || p.selectionDigest != review.selectionDigest || !slices.Equal(p.Findings, review.Findings) || !slices.Equal(p.AlwaysKeep, review.AlwaysKeep) || !slices.Equal(p.UserExclusions, review.UserExclusions) || !slices.Equal(p.Excluded, review.Excluded) || !slices.Equal(p.Exclusions, review.Exclusions) {
		return failed("plan_changed", "sumber atau tujuan berubah; jalankan plan baru")
	}
	return nil
}
