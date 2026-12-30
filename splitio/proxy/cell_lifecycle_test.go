package proxy

import (
	"context"
	"errors"
	"testing"
)

func TestImportFailureSurvivesSuccessfulFollowUpRefresh(t *testing.T) {
	coordinator := &cellRefreshCoordinator{}
	importErr := errors.New("import failed")
	refreshCalls := 0

	err := coordinator.doImport(
		context.Background(),
		func(ctx context.Context) error {
			if err := coordinator.do(ctx, func(context.Context) error { return nil }); !errors.Is(err, errCellRefreshCoalesced) {
				t.Errorf("follow-up refresh request error = %v, want coalesced", err)
			}
			return importErr
		},
		func(context.Context) error {
			refreshCalls++
			return nil
		},
	)
	if !errors.Is(err, importErr) {
		t.Fatalf("import result = %v, want original import error", err)
	}
	if refreshCalls != 1 {
		t.Fatalf("follow-up refresh calls = %d, want 1", refreshCalls)
	}

	coordinator.mutex.Lock()
	defer coordinator.mutex.Unlock()
	if coordinator.running || coordinator.runAgain || coordinator.done != nil {
		t.Fatalf("terminal coordinator state is dirty: running=%t runAgain=%t done=%v", coordinator.running, coordinator.runAgain, coordinator.done)
	}
}
