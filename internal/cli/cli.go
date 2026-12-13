package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/muesli/cancelreader"

	"project-archive/internal/archive"
	"project-archive/internal/tui"
)

type commandError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *commandError) Error() string { return e.Message }

type envelope struct {
	OK     bool          `json:"ok"`
	Result any           `json:"result"`
	Error  *commandError `json:"error"`
}

type archiveOutcome struct {
	archive.ArchiveResult
	Preview *archive.PlanResult `json:"preview,omitempty"`
	Retry   string              `json:"retry_command,omitempty"`
}

func Run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer, interactive bool) int {
	a, err := parse(args)
	c := invocation{args: a, in: in, out: out, errOut: errOut, interactive: interactive}
	if err != nil {
		return c.report(ctx, nil, &commandError{"usage", err.Error()})
	}
	if a.command == "help" {
		return c.report(ctx, usage, nil)
	}
	if a.command == "archive-stale" && !a.yes {
		return c.report(ctx, nil, &commandError{"confirmation_required", "archive-stale memerlukan --yes; tinjau kandidat dengan scan"})
	}
	if a.command == "" && (!interactive || a.json) {
		return c.report(ctx, nil, &commandError{"usage", "pilih perintah atau gunakan terminal interaktif untuk membuka TUI"})
	}
	if err := ctx.Err(); err != nil {
		return c.report(ctx, nil, err)
	}
	cfg, err := archive.LoadConfig(a.config)
	if err != nil {
		return c.report(ctx, nil, &commandError{"config", err.Error()})
	}
	c.cfg = cfg
	c.svc = &archive.Service{Config: cfg}
	if a.command == "" {
		return c.report(ctx, nil, tui.Run(ctx, c.svc, cfg, in, out))
	}
	result, err := c.execute(ctx)
	return c.report(ctx, result, err)
}

type invocation struct {
	args        arguments
	interactive bool
	in          io.Reader
	out, errOut io.Writer
	cfg         archive.Config
	svc         archive.Operations
}

func (c invocation) execute(ctx context.Context) (any, error) {
	a := c.args
	switch a.command {
	case "plan":
		return c.svc.Plan(ctx, a.operand)
	case "scan":
		return c.svc.ScanStale(ctx)
	case "archive":
		return c.archive(ctx)
	}
	if c.cfg.Remote == "" {
		return nil, &commandError{"config", "remote belum dikonfigurasi"}
	}
	switch a.command {
	case "archive-stale":
		return c.svc.ArchiveStale(ctx, a.yes, c.progress())
	case "list":
		result, err := c.svc.List(ctx)
		if err != nil {
			return nil, err
		}
		return result, nil
	case "restore":
		return c.svc.Restore(ctx, a.operand, a.to, c.progress())
	case "delete":
		return c.delete(ctx)
	case "import-legacy":
		if !a.json {
			fmt.Fprintf(c.errOut, "Sumber lama tidak akan dihapus: %s\n", terminalText(a.operand))
			if a.legacyID == "" {
				fmt.Fprintln(c.errOut, "Semua item lama akan diproses.")
			} else {
				fmt.Fprintf(c.errOut, "Item lama: %s\n", terminalText(a.legacyID))
			}
		}
		return c.svc.ImportLegacy(ctx, a.operand, a.legacyID)
	default:
		return nil, &commandError{"usage", "perintah tidak dikenal"}
	}
}

func (c invocation) archive(ctx context.Context) (archiveOutcome, error) {
	a := c.args
	plan, err := c.svc.Plan(ctx, a.operand)
	result := archiveOutcome{ArchiveResult: archive.ArchiveResult{
		Source: plan.Source, Remote: plan.Remote, ArchiveStatus: "not_ready", SourceStatus: "kept",
	}}
	if !a.keep || err != nil || len(plan.Blockers) > 0 {
		result.Preview = &plan
	}
	if !a.json && (a.resume == "" || result.Preview != nil) {
		title := "Pratinjau: Arsipkan & hapus folder lokal"
		if a.keep {
			title = "Pratinjau: Arsipkan & simpan sumber"
			if a.resume != "" {
				title = "Pemeriksaan sumber saat ini (bukan isi arsip yang dilanjutkan)"
			}
		}
		if _, err := fmt.Fprintln(c.errOut, title); err != nil {
			return result, err
		}
		if err := printPlan(c.errOut, plan); err != nil {
			return result, err
		}
	}
	if err != nil {
		return result, err
	}
	if c.cfg.Remote == "" {
		return result, &commandError{"config", "remote belum dikonfigurasi"}
	}
	if len(plan.Blockers) > 0 {
		return result, &commandError{"blocked", plan.Blockers[0]}
	}
	if !a.keep {
		if !a.json {
			if _, err := fmt.Fprintln(c.errOut, "Tutup editor dan watcher. Pastikan tidak ada proses lain yang menulis ke sumber."); err != nil {
				return result, err
			}
		}
		if err := c.confirm(ctx); err != nil {
			return result, err
		}
	}
	result.ArchiveResult, err = c.svc.Archive(ctx, plan, archive.ArchiveOptions{
		KeepSource: a.keep, Confirmed: !a.keep, ResumeID: a.resume, OnProgress: c.progress(),
	})
	if result.RetryPath != "" && result.ID != "" {
		result.Retry = c.command("archive", []string{"--resume", result.ID, "--keep-source"}, result.Source)
	}
	return result, err
}

func (c invocation) delete(ctx context.Context) (archive.DeleteResult, error) {
	id := c.args.operand
	result := archive.DeleteResult{ID: id, Remote: c.cfg.Remote, Stage: "review"}
	info, err := c.svc.Inspect(ctx, id)
	if err != nil {
		return result, err
	}
	result.Name = info.Name
	if !c.args.json {
		if _, err := fmt.Fprintf(c.errOut, "Pratinjau: Hapus arsip dari remote\nNama: %s\nID: %s\nRemote: %s\nArsip ini mungkin satu-satunya salinan proyek.\n",
			terminalText(info.Name), terminalText(id), terminalText(result.Remote)); err != nil {
			return result, err
		}
	}
	if err := c.confirm(ctx); err != nil {
		return result, err
	}
	deleted, err := c.svc.Delete(ctx, id, true)
	if deleted.Name == "" {
		deleted.Name = info.Name
	}
	return deleted, err
}

func (c invocation) confirm(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.args.yes {
		return nil
	}
	if c.args.json || !c.interactive {
		return &commandError{"confirmation_required", "penghapusan tanpa prompt memerlukan --yes"}
	}
	if _, err := fmt.Fprint(c.errOut, "Ketik yes untuk melanjutkan: "); err != nil {
		return fmt.Errorf("menampilkan prompt penghapusan: %w", err)
	}
	defer fmt.Fprintln(c.errOut)

	input, err := cancelreader.NewReader(c.in)
	if err != nil {
		return fmt.Errorf("membuka input konfirmasi: %w", err)
	}
	defer input.Close()
	answer := make(chan bool, 1)
	go func() {
		line, err := bufio.NewReader(input).ReadSlice('\n')
		answer <- err == nil && (string(line) == "yes\n" || string(line) == "yes\r\n")
	}()
	select {
	case <-ctx.Done():
		if input.Cancel() {
			<-answer
		}
		return ctx.Err()
	case yes := <-answer:
		if err := ctx.Err(); err != nil {
			return err
		}
		if !yes {
			return &commandError{"cancelled", "konfirmasi dibatalkan"}
		}
		return nil
	}
}

func (c invocation) command(action string, flags []string, operand string) string {
	var line strings.Builder
	line.WriteString("project-archive")
	arg := func(value string) {
		line.WriteString(" '")
		line.WriteString(strings.ReplaceAll(value, "'", "'\\''"))
		line.WriteByte('\'')
	}
	if c.args.config != "" {
		arg("--config=" + c.args.config)
	}
	line.WriteByte(' ')
	line.WriteString(action)
	for _, flag := range flags {
		arg(flag)
	}
	line.WriteString(" --")
	arg(operand)
	return line.String()
}

func (c invocation) report(ctx context.Context, result any, err error) int {
	code := 0
	var failure *commandError
	if err != nil {
		code = 1
		if !errors.As(err, &failure) {
			failure = &commandError{archive.ErrorCode(err), err.Error()}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				failure.Code = "cancelled"
				if err == context.Canceled || err == context.DeadlineExceeded {
					failure.Message = "operasi dibatalkan"
				}
			}
		}
		switch failure.Code {
		case "usage", "config", "confirmation_required":
			code = 2
		case "cancelled":
			code = 130
		}
	}
	if c.args.json {
		if err := json.NewEncoder(c.out).Encode(envelope{OK: failure == nil, Result: result, Error: failure}); err != nil && code == 0 {
			return 1
		}
		return code
	}
	if err := c.printResult(result, failure == nil); err != nil && code == 0 {
		fmt.Fprintf(c.errOut, "Gagal menulis hasil: %s\n", terminalText(err.Error()))
		return 1
	}
	if failure != nil {
		fmt.Fprintf(c.errOut, "%s\n", terminalText(failure.Message))
		if failure.Code == "usage" {
			fmt.Fprint(c.errOut, usage)
		}
	}
	return code
}
