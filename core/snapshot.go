package core

import (
	"errors"
	"time"
)

// snapshotTimeout bounds how long Snapshot waits for the engine's completion
// callback, so a capture that never completes cannot hang the caller.
const snapshotTimeout = 15 * time.Second

var (
	errSnapshotNoWebView = errors.New("glaze: snapshot before the web view exists")
	errSnapshotTimeout   = errors.New("glaze: snapshot timed out")
	errSnapshotUIThread  = errors.New("glaze: Snapshot called from the UI thread; call it from another goroutine")
)
