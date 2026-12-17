package core

import (
	"errors"
	"time"
	"unsafe"

	"github.com/ebitengine/purego/objc"
)

// Snapshot uses takeSnapshotWithConfiguration:completionHandler:, whose
// completion WebKit delivers on the main queue that Run drains.
func (w *webview) Snapshot() ([]byte, error) {
	if onMainThread() {
		return nil, errSnapshotUIThread
	}
	type result struct {
		png []byte
		err error
	}
	done := make(chan result, 1)

	performOnMain(func() {
		if w.webView == 0 {
			done <- result{err: errSnapshotNoWebView}
			return
		}
		autorelease(func() {
			// nil (before 10.13) also means the visible rect at native scale.
			var cfg objc.ID
			cls := objc.GetClass("WKSnapshotConfiguration")
			if cls != 0 {
				cfg = objc.ID(cls).Send(sel("new")).Send(sel("autorelease"))
			}
			// WebKit copies the block; this reference is released below.
			block := objc.NewBlock(func(_ objc.Block, image objc.ID, _ objc.ID) {
				if image == 0 {
					done <- result{err: errors.New("glaze: snapshot returned no image")}
					return
				}
				png, err := pngFromNSImage(image)
				done <- result{png: png, err: err}
			})
			w.webView.Send(sel("takeSnapshotWithConfiguration:completionHandler:"), cfg, block)
			block.Release()
		})
	})

	select {
	case r := <-done:
		return r.png, r.err
	case <-time.After(snapshotTimeout):
		// Reached when the UI runs off the main thread and calls Snapshot
		// itself: the main queue is never drained.
		return nil, errSnapshotTimeout
	}
}

func pngFromNSImage(image objc.ID) ([]byte, error) {
	ti := image.Send(sel("TIFFRepresentation"))
	if ti == 0 {
		return nil, errors.New("glaze: snapshot image has no TIFF representation")
	}
	rep := class("NSBitmapImageRep").Send(sel("imageRepWithData:"), ti)
	if rep == 0 {
		return nil, errors.New("glaze: could not build a bitmap representation")
	}
	const nsBitmapImageFileTypePNG = 4
	data := rep.Send(sel("representationUsingType:properties:"), uint64(nsBitmapImageFileTypePNG), objc.ID(0))
	if data == 0 {
		return nil, errors.New("glaze: PNG encoding failed")
	}
	n := objc.Send[int](data, sel("length"))
	ptr := objc.Send[unsafe.Pointer](data, sel("bytes"))
	if n <= 0 || ptr == nil {
		return nil, errors.New("glaze: PNG representation is empty")
	}
	// The NSData is autoreleased: copy out before the pool drains.
	out := make([]byte, n)
	copy(out, unsafe.Slice((*byte)(ptr), n)) // #nosec G103 -- reading an NSData buffer
	return out, nil
}
