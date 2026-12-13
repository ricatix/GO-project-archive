package tui

import (
	"context"
	"sync"

	tea "github.com/charmbracelet/bubbletea"

	"project-archive/internal/archive"
)

type operation struct {
	cancel   context.CancelFunc
	updates  chan archive.Progress
	finished chan struct{}
	mu       sync.Mutex
}

type operationProgress struct {
	op    *operation
	value archive.Progress
}

type operationResult struct {
	value any
	err   error
}

func (m *model) startOperation(name string, run func(context.Context, func(archive.Progress)) (any, error)) tea.Cmd {
	ctx, cancel := context.WithCancel(m.ctx)
	op := &operation{cancel: cancel, updates: make(chan archive.Progress, 1), finished: make(chan struct{})}
	m.open(activity)
	m.operation, m.opName = op, name
	m.progress, m.result, m.opErr, m.canceling = archive.Progress{}, nil, nil, false
	return tea.Batch(func() tea.Msg {
		defer close(op.finished)
		value, err := run(ctx, op.publish)
		return operationResult{value, err}
	}, op.nextProgress())
}

func (op *operation) publish(p archive.Progress) {
	if p.TotalBytes != nil {
		total := *p.TotalBytes
		p.TotalBytes = &total
	}
	op.mu.Lock()
	defer op.mu.Unlock()
	select {
	case <-op.updates:
	default:
	}
	op.updates <- p
}

func (op *operation) nextProgress() tea.Cmd {
	return func() tea.Msg {
		select {
		case p := <-op.updates:
			return operationProgress{op, p}
		case <-op.finished:
			return nil
		}
	}
}
