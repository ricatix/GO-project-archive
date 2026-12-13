package tui

import (
	"context"
	"io"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"project-archive/internal/archive"
)

// Run keeps the terminal open until a pending mutation reports its final state.
func Run(ctx context.Context, svc archive.Operations, cfg archive.Config, in io.Reader, out io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m := newModel(ctx, svc, cfg)
	p := tea.NewProgram(m, tea.WithInput(in), tea.WithOutput(out), tea.WithoutSignalHandler())
	go func() {
		<-ctx.Done()
		p.Send(cancelMsg{ctx.Err()})
	}()
	if _, err := p.Run(); err != nil {
		return err
	}
	return m.quitErr
}

type page uint8

const (
	browse page = iota
	projectReview
	sourceConfirmation
	restoreReview
	deleteReview
	importReview
	importConfirmation
	activity
	warnings
)

type lookupKind uint8

const (
	projectsLookup lookupKind = iota
	catalogLookup
	planLookup
	deleteLookup
)

type lookupRequest struct {
	kind lookupKind
	arg  string
}

type lookupResult struct {
	req   *lookupRequest
	value any
	err   error
}

type cancelMsg struct{ err error }

type model struct {
	ctx context.Context
	svc archive.Operations
	cfg archive.Config

	page         page
	archives     bool
	width        int
	height       int
	index        int
	scroll       int
	details      []string
	detailsWidth int
	detailsHelp  string
	notice       string
	projects     []archive.Project
	projectDir   string
	projectFocus string
	catalog      archive.Catalog
	projectRows  []int
	archiveRows  []int
	query        [2]field
	filtering    bool
	oldQuery     string
	listErr      error
	plan         archive.PlanResult
	planErr      error
	info         archive.ArchiveInfo
	deleteSource bool
	deleteErr    error
	to           field
	legacyRoot   field
	legacyID     field
	editLegacyID bool

	lookup       *lookupRequest
	wantedLookup *lookupRequest
	cancelLookup context.CancelFunc
	operation    *operation
	opName       string
	progress     archive.Progress
	result       any
	opErr        error
	canceling    bool
	quitErr      error
}

func newModel(ctx context.Context, svc archive.Operations, cfg archive.Config) *model {
	return &model{ctx: ctx, svc: svc, cfg: cfg, projectDir: cfg.ProjectsRoot, width: 80, height: 24}
}

func (m *model) Init() tea.Cmd { return m.refresh() }

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
		if msg.Height > 0 {
			m.height = msg.Height
		}
	case cancelMsg:
		cmd = m.quit(msg.err)
	case lookupResult:
		cmd = m.acceptLookup(msg)
	case operationProgress:
		if m.operation == msg.op {
			m.progress = msg.value
			cmd = msg.op.nextProgress()
		}
	case operationResult:
		m.operation.cancel()
		m.operation = nil
		m.result, m.opErr = msg.value, msg.err
		m.scroll, m.details = 0, nil
		if m.quitErr == nil {
			m.quitErr = m.ctx.Err()
		}
		if m.quitErr != nil {
			cmd = tea.Quit
		}
	case tea.KeyMsg:
		cmd = m.key(msg)
	}
	return m, cmd
}

func (m *model) quit(err error) tea.Cmd {
	if m.operation == nil {
		m.quitErr = err
		m.stopLookup()
		return tea.Quit
	}
	m.quitErr = err
	m.canceling = true
	m.operation.cancel()
	return nil
}

func (m *model) open(p page) {
	m.page, m.scroll, m.notice, m.filtering = p, 0, "", false
	m.details = nil
}

func (m *model) key(k tea.KeyMsg) tea.Cmd {
	if k.Type == tea.KeyCtrlC {
		return m.quit(context.Canceled)
	}
	if m.operation != nil {
		if k.Type == tea.KeyEsc {
			m.canceling = true
			m.operation.cancel()
		}
		return nil
	}
	if m.page == browse {
		return m.browseKey(k)
	}
	switch m.page {
	case sourceConfirmation, deleteReview, importConfirmation:
		if m.page == deleteReview && m.wantedLookup != nil {
			if k.Type == tea.KeyEsc {
				return m.cancelConfirmation()
			}
			return nil
		}
		if k.Type == tea.KeyPgUp || k.Type == tea.KeyPgDown {
			m.scrollDetails(k)
			return nil
		}
		if !letter(k, "y") || (m.page == deleteReview && m.deleteErr != nil) {
			return m.cancelConfirmation()
		}
		switch m.page {
		case sourceConfirmation:
			return m.archiveProject(false)
		case deleteReview:
			id := m.info.ID
			return m.startOperation("Hapus arsip", func(ctx context.Context, _ func(archive.Progress)) (any, error) {
				return m.svc.Delete(ctx, id, true)
			})
		case importConfirmation:
			root, id := m.legacyRoot.value, m.legacyID.value
			return m.startOperation("Impor arsip lama", func(ctx context.Context, _ func(archive.Progress)) (any, error) {
				return m.svc.ImportLegacy(ctx, root, id)
			})
		}
	case projectReview:
		switch k.Type {
		case tea.KeyEsc:
			m.open(browse)
		case tea.KeyUp, tea.KeyDown, tea.KeyTab:
			if len(m.plan.Blockers) != 0 {
				m.scrollDetails(k)
			} else {
				m.deleteSource = !m.deleteSource
				m.scroll, m.details = 0, nil
			}
		case tea.KeyEnter:
			if len(m.plan.Blockers) != 0 {
				return nil
			}
			if m.deleteSource {
				m.open(sourceConfirmation)
				return nil
			}
			return m.archiveProject(true)
		default:
			m.scrollDetails(k)
		}
	case restoreReview:
		switch k.Type {
		case tea.KeyEsc:
			m.open(browse)
		case tea.KeyEnter:
			if m.to.invalid {
				return nil
			}
			id, to := m.info.ID, m.to.value
			return m.startOperation("Pulihkan arsip", func(ctx context.Context, progress func(archive.Progress)) (any, error) {
				return m.svc.Restore(ctx, id, to, progress)
			})
		default:
			m.to.edit(k)
		}
	case importReview:
		switch k.Type {
		case tea.KeyEsc:
			m.open(browse)
		case tea.KeyTab, tea.KeyShiftTab, tea.KeyUp, tea.KeyDown:
			m.editLegacyID = !m.editLegacyID
		case tea.KeyEnter:
			if m.legacyRoot.invalid || m.legacyID.invalid {
				return nil
			}
			if strings.TrimSpace(m.legacyRoot.value) != "" {
				m.open(importConfirmation)
			} else {
				m.notice = "Isi folder arsip lama sebelum melanjutkan."
			}
		default:
			if m.editLegacyID {
				m.legacyID.edit(k)
			} else {
				m.legacyRoot.edit(k)
				m.notice = ""
			}
		}
	case activity:
		switch {
		case k.Type == tea.KeyTab:
			m.archives = !m.archives
			return m.refresh()
		case k.Type == tea.KeyEsc || letter(k, "r"):
			return m.refresh()
		case letter(k, "q"):
			return m.quit(nil)
		case letter(k, "d"):
			if r, ok := m.result.(archive.DeleteResult); ok && m.opErr != nil && r.ID != "" {
				return m.reviewDelete(r.ID)
			}
		default:
			m.scrollDetails(k)
		}
	case warnings:
		if k.Type == tea.KeyEsc {
			m.open(browse)
		} else {
			m.scrollDetails(k)
		}
	}
	return nil
}

func (m *model) cancelConfirmation() tea.Cmd {
	from := m.page
	m.open(browse)
	m.notice = "Konfirmasi dibatalkan."
	if from == deleteReview && m.wantedLookup != nil {
		m.stopLookup()
	}
	return nil
}

func letter(k tea.KeyMsg, want string) bool {
	return k.Type == tea.KeyRunes && !k.Paste && !k.Alt && string(k.Runes) == want
}

func (m *model) archiveProject(keepSource bool) tea.Cmd {
	plan := m.plan
	return m.startOperation("Arsipkan proyek", func(ctx context.Context, progress func(archive.Progress)) (any, error) {
		return m.svc.Archive(ctx, plan, archive.ArchiveOptions{KeepSource: keepSource, Confirmed: !keepSource, OnProgress: progress})
	})
}

func (m *model) reviewDelete(id string) tea.Cmd {
	m.open(deleteReview)
	m.info, m.deleteErr = archive.ArchiveInfo{}, nil
	return m.request(deleteLookup, id)
}

func (m *model) browseKey(k tea.KeyMsg) tea.Cmd {
	if m.filtering {
		q := m.filterField()
		switch k.Type {
		case tea.KeyEnter:
			if !q.invalid {
				m.filtering = false
			}
		case tea.KeyEsc:
			m.filtering = false
			q.set(m.oldQuery)
			return m.filterRows()
		case tea.KeyTab:
			m.filtering = false
			m.archives = !m.archives
			return m.refresh()
		default:
			old := q.value
			q.edit(k)
			if old != q.value {
				return m.filterRows()
			}
		}
		return nil
	}
	switch {
	case k.Type == tea.KeyTab:
		m.archives = !m.archives
		return m.refresh()
	case letter(k, "r"):
		return m.refresh()
	case letter(k, "q"):
		return m.quit(nil)
	case letter(k, "/"):
		m.filtering = true
		m.oldQuery = m.filterField().value
		m.notice = ""
	case k.Type == tea.KeyEsc:
		if m.filterField().value != "" {
			m.filterField().set("")
			return m.filterRows()
		}
	case !m.archives && k.Type == tea.KeyRight && len(m.projectRows) > 0:
		m.projectDir = m.projects[m.projectRows[m.index]].Path
		m.projectFocus = ""
		m.query[0].set("")
		return m.refresh()
	case !m.archives && k.Type == tea.KeyLeft && m.projectDir != m.cfg.ProjectsRoot:
		m.projectFocus, m.projectDir = m.projectDir, filepath.Dir(m.projectDir)
		m.query[0].set("")
		return m.refresh()
	case k.Type == tea.KeyUp || k.Type == tea.KeyDown:
		n := len(m.projectRows)
		if m.archives {
			n = len(m.archiveRows)
		}
		if n != 0 {
			delta := 1
			if k.Type == tea.KeyUp {
				delta = -1
			}
			next := min(max(m.index+delta, 0), n-1)
			if next != m.index {
				m.index = next
				m.notice = ""
				return m.selectedPlan()
			}
		}
	case k.Type == tea.KeyEnter:
		if m.archives && len(m.archiveRows) > 0 {
			m.info = m.catalog.Archives[m.archiveRows[m.index]]
			m.to.set("")
			m.open(restoreReview)
		} else if !m.archives && len(m.projectRows) > 0 && m.wantedLookup == nil && m.planErr == nil {
			m.deleteSource = false
			m.open(projectReview)
		}
	case m.archives && letter(k, "d") && len(m.archiveRows) > 0:
		return m.reviewDelete(m.catalog.Archives[m.archiveRows[m.index]].ID)
	case m.archives && letter(k, "i") && m.cfg.Remote != "" && m.wantedLookup == nil:
		m.legacyRoot.set("/Volumes/EXTERNAL/Project-Archive")
		m.legacyID.set("")
		m.editLegacyID = false
		m.open(importReview)
	case m.archives && letter(k, "w") && len(m.catalog.Warnings) != 0:
		m.open(warnings)
	}
	return nil
}

func (m *model) filterField() *field {
	if m.archives {
		return &m.query[1]
	}
	return &m.query[0]
}

func (m *model) filterRows() tea.Cmd { return m.filterRowsAt("") }

func (m *model) filterRowsAt(focus string) tea.Cmd {
	q := strings.ToLower(m.filterField().value)
	match := func(s string) bool { return strings.Contains(strings.ToLower(s), q) }
	m.index = 0
	if m.archives {
		m.archiveRows = m.archiveRows[:0]
		for i, a := range m.catalog.Archives {
			if q == "" || match(a.Name) || match(a.ID) || match(a.LegacyID) {
				m.archiveRows = append(m.archiveRows, i)
			}
		}
	} else {
		m.projectRows = m.projectRows[:0]
		for i, p := range m.projects {
			if q == "" || match(p.Name) {
				if p.Path == focus {
					m.index = len(m.projectRows)
				}
				m.projectRows = append(m.projectRows, i)
			}
		}
	}
	return m.selectedPlan()
}

func (m *model) selectedPlan() tea.Cmd {
	if m.archives {
		return nil
	}
	m.plan, m.planErr = archive.PlanResult{}, nil
	if len(m.projectRows) != 0 {
		m.projectFocus = m.projects[m.projectRows[m.index]].Path
		return m.request(planLookup, m.projectFocus)
	}
	m.projectFocus = ""
	if m.wantedLookup != nil && m.wantedLookup.kind == planLookup {
		m.stopLookup()
	}
	return nil
}

func (m *model) refresh() tea.Cmd {
	m.open(browse)
	m.listErr = nil
	m.stopLookup()
	if m.archives {
		m.catalog, m.archiveRows = archive.Catalog{}, nil
		if m.cfg.Remote == "" {
			return nil
		}
		return m.request(catalogLookup, "")
	}
	m.projects, m.projectRows = nil, nil
	m.index, m.plan, m.planErr = 0, archive.PlanResult{}, nil
	return m.request(projectsLookup, m.projectDir)
}

// Keep at most one lookup in flight, even when movement or filtering outruns I/O.
func (m *model) request(kind lookupKind, arg string) tea.Cmd {
	if r := m.wantedLookup; r != nil && r.kind == kind && r.arg == arg {
		return nil
	}
	m.wantedLookup = &lookupRequest{kind, arg}
	if m.lookup != nil {
		m.cancelLookup()
		return nil
	}
	return m.startLookup()
}

func (m *model) stopLookup() {
	m.wantedLookup = nil
	if m.lookup != nil {
		m.cancelLookup()
	}
}

func (m *model) startLookup() tea.Cmd {
	r := m.wantedLookup
	if r == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.lookup, m.cancelLookup = r, cancel
	return func() tea.Msg {
		var v any
		var err error
		switch r.kind {
		case projectsLookup:
			v, err = m.svc.Projects(ctx, r.arg)
		case catalogLookup:
			v, err = m.svc.List(ctx)
		case planLookup:
			v, err = m.svc.Plan(ctx, r.arg)
		case deleteLookup:
			v, err = m.svc.Inspect(ctx, r.arg)
		}
		return lookupResult{req: r, value: v, err: err}
	}
}

func (m *model) acceptLookup(msg lookupResult) tea.Cmd {
	m.cancelLookup()
	m.lookup = nil
	if msg.req != m.wantedLookup {
		return m.startLookup()
	}
	m.wantedLookup = nil
	switch msg.req.kind {
	case projectsLookup:
		m.projects, m.listErr = msg.value.([]archive.Project), msg.err
		return m.filterRowsAt(m.projectFocus)
	case catalogLookup:
		m.catalog, m.listErr = msg.value.(archive.Catalog), msg.err
		return m.filterRows()
	case planLookup:
		m.plan, m.planErr = msg.value.(archive.PlanResult), msg.err
	case deleteLookup:
		m.info, m.deleteErr = msg.value.(archive.ArchiveInfo), msg.err
		m.details = nil
	}
	return nil
}
