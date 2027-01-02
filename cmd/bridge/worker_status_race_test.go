package main

import (
	"io"
	"sync"
	"testing"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
)

// TestAddCameraStatusWritesAreRaceFree pins the locking rule from issue #256:
// addCamera publishes a *CameraWorkerStatus under workerStatusMu, then writes
// its fields. The console's camera list (getWorkerStatus) and the health
// heartbeat (buildAPIHealthRequest) read the same fields under RLock. A write
// that skips the lock races those readers, and -race flags it here.
//
// The bogus camera type makes addCamera fail at createCamera, so the loop
// exercises the failure-path writes without an orchestrator or network. The
// fix routes every status write through one locked helper, so the failure and
// success paths share the same rule.
func TestAddCameraStatusWritesAreRaceFree(t *testing.T) {
	bridge := &Bridge{
		log:                logger.New(logger.Config{Level: "error", Format: "text", Output: io.Discard}),
		cameraWorkerStatus: make(map[string]*CameraWorkerStatus),
	}

	bad := config.Camera{
		ID:          "racecam",
		Type:        "bogus",
		SnapshotURL: "http://127.0.0.1:1/snapshot.jpg",
	}

	// Reader stands in for the console poll and the health heartbeat. It
	// spins so a single unsynchronized writer access is caught without
	// relying on wall-clock overlap.
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for i := 0; i < 2; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				bridge.getWorkerStatus("racecam")
			}
		}()
	}

	for i := 0; i < 500; i++ {
		if err := bridge.addCamera(bad); err == nil {
			t.Fatal("addCamera: expected createCamera to reject the bogus type")
		}
	}

	close(stop)
	readers.Wait()
}
