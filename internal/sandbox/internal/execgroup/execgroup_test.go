package execgroup

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCancellationRetainsTraceAndBoundsUnreachableSandbox(t *testing.T) {
	type key struct{}
	parent, cancel := context.WithCancel(context.WithValue(t.Context(), key{}, "trace"))
	cancel()
	done := make(chan error, 1)
	go func() {
		Cancel(parent, "/tmp/.map-exec-hung", func(ctx context.Context, _ []string) {
			if ctx.Err() != nil || ctx.Value(key{}) != "trace" {
				done <- errors.New("cleanup lost request values or inherited cancellation")
				return
			}
			<-ctx.Done()
			done <- ctx.Err()
		})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("cleanup ended with %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the cleanup context did not expire")
	}
}
