package proton_api_bridge

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"
)

// A failed block must not keep the other blocks' places in the
// semaphore: each upload that failed used to leak them, until no upload
// could start at all.
func TestUploadBlocksGivesBackPlacesOnError(t *testing.T) {
	const places, blocks = 8, 8
	sem := semaphore.NewWeighted(places)
	boom := errors.New("boom")
	for round := 0; round < 3; round++ { // enough failures to use up every place
		late := make(chan struct{})
		// A leaked place shows as a round that can't start a block.
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := uploadBlocks(rctx, sem, blocks, func(ctx context.Context, i int) error {
			switch {
			case i == 0:
				return boom
			case i%2 == 0:
				<-ctx.Done() // a block that stops when cancelled
				return ctx.Err()
			default:
				<-late // a block that ends after the upload gave up
				return nil
			}
		})
		if !errors.Is(err, boom) {
			t.Fatalf("round %d: got %v, want boom", round, err)
		}
		rcancel()
		close(late)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sem.Acquire(ctx, places); err != nil {
		t.Fatalf("places were not all given back: %v", err)
	}
}

func TestUploadBlocksRunsEveryBlock(t *testing.T) {
	sem := semaphore.NewWeighted(2)
	done := make(chan int, 5)
	if err := uploadBlocks(context.Background(), sem, 5, func(ctx context.Context, i int) error {
		done <- i
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(done) != 5 {
		t.Fatalf("%d blocks ran, want 5", len(done))
	}
	if !sem.TryAcquire(2) {
		t.Fatal("places not given back")
	}
}
