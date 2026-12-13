package archive

import (
	"context"
	"time"

	"project-archive/internal/snapshot"
)

type Finding = snapshot.Finding

type Service struct{ Config Config }
type Project struct {
	Name string `json:"name"`
	Path string `json:"path"`
}
type PlanResult struct {
	PolicyVersion      int       `json:"policy_version"`
	Findings           []Finding `json:"findings"`
	AlwaysKeep         []string  `json:"always_keep"`
	UserExclusions     []string  `json:"user_exclusions"`
	selectionDigest    string
	Source             string   `json:"source"`
	SourceRel          string   `json:"source_rel"`
	Remote             string   `json:"remote"`
	Exclusions         []string `json:"exclusions"`
	Excluded           []string `json:"excluded"`
	Blockers           []string `json:"blockers"`
	Warnings           []string `json:"warnings"`
	SourceBytes        *int64   `json:"source_bytes"`
	EstimatedPackBytes *int64   `json:"estimated_pack_bytes"`
	EstimatedFreeBytes *int64   `json:"estimated_free_bytes"`
	device, inode      uint64
	entries            int
}
type Progress struct {
	Stage      string
	DoneBytes  int64
	TotalBytes *int64
}
type ArchiveOptions struct {
	recheckStale          func(context.Context, string) error
	KeepSource, Confirmed bool
	ResumeID              string
	OnProgress            func(Progress)
}
type ArchiveResult struct {
	ID             string `json:"id,omitempty"`
	Source         string `json:"source"`
	Remote         string `json:"remote"`
	ArchiveStatus  string `json:"archive_status"`
	SourceStatus   string `json:"source_status"`
	ArchiveBytes   *int64 `json:"archive_bytes"`
	RetryPath      string `json:"retry_path,omitempty"`
	QuarantinePath string `json:"quarantine_path,omitempty"`
}
type Manifest struct {
	Version          int           `json:"version"`
	ID               string        `json:"id"`
	Name             string        `json:"name"`
	SourceRel        string        `json:"source_rel"`
	ArchivedAt       string        `json:"archived_at"`
	SizeBytes        int64         `json:"size_bytes"`
	SHA256           string        `json:"sha256"`
	Exclusions       []string      `json:"exclusions"`
	Policy           *PolicyRecord `json:"policy,omitempty"`
	LegacyID         string        `json:"legacy_id,omitempty"`
	LegacyArchivedAt string        `json:"legacy_archived_at,omitempty"`
}
type ArchiveInfo struct {
	Manifest
	Ready bool `json:"ready"`
}
type Catalog struct {
	Archives []ArchiveInfo `json:"archives"`
	Warnings []string      `json:"warnings"`
}
type RestoreResult struct {
	ID          string `json:"id"`
	Destination string `json:"destination"`
}
type DeleteResult struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Remote string `json:"remote"`
	Stage  string `json:"stage"`
}
type ImportItem struct {
	LegacyID  string `json:"legacy_id"`
	ID        string `json:"id,omitempty"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	RetryPath string `json:"retry_path,omitempty"`
}
type ImportResult struct {
	Items []ImportItem `json:"items"`
}
type StaleCandidate struct {
	Source       string     `json:"source"`
	SourceRel    string     `json:"source_rel"`
	Status       string     `json:"status"`
	Detail       string     `json:"detail,omitempty"`
	LastCommitAt *time.Time `json:"last_commit_at,omitempty"`
}

type StaleScan struct {
	AgeDays int              `json:"age_days"`
	Items   []StaleCandidate `json:"items"`
}

type StaleArchiveItem struct {
	SourceRel string         `json:"source_rel"`
	State     string         `json:"state"`
	Archive   *ArchiveResult `json:"archive,omitempty"`
	ErrorCode string         `json:"error_code,omitempty"`
	Detail    string         `json:"detail,omitempty"`
}

type StaleBatch struct {
	Scan  StaleScan          `json:"scan"`
	Items []StaleArchiveItem `json:"items"`
}

type Operations interface {
	ScanStale(context.Context) (StaleScan, error)
	ArchiveStale(context.Context, bool, func(Progress)) (StaleBatch, error)
	Projects(context.Context, string) ([]Project, error)
	Plan(context.Context, string) (PlanResult, error)
	Archive(context.Context, PlanResult, ArchiveOptions) (ArchiveResult, error)
	List(context.Context) (Catalog, error)
	Inspect(context.Context, string) (ArchiveInfo, error)
	Restore(context.Context, string, string, func(Progress)) (RestoreResult, error)
	Delete(context.Context, string, bool) (DeleteResult, error)
	ImportLegacy(context.Context, string, string) (ImportResult, error)
}
