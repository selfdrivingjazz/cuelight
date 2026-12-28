package runtime

import (
	"context"
	"io"
	"slices"
)

// Half-open byte offsets. The flight publishes only bytes actually written,
// never the logical length of a file with holes.
type byteSpan struct{ start, end int64 }

func (flight *assetFlight) readableLocked(off int64) int64 {
	for _, span := range flight.ranges {
		if span.start > off {
			break
		}
		if off < span.end {
			// Let a decoder consume a detached tail (including its index),
			// but never finish a full-body read until verification passes.
			if span.start == 0 && span.end == flight.asset.Bytes {
				return span.end - off - 1
			}
			return span.end - off
		}
	}
	return 0
}

func (flight *assetFlight) gapLocked(off int64) byteSpan {
	for _, span := range flight.ranges {
		if off < span.start {
			return byteSpan{off, span.start}
		}
		off = max(off, span.end)
	}
	return byteSpan{off, flight.asset.Bytes}
}

// A new decoder range can jump ahead of a blocked sequential response. Small
// read-aheads are cheaper to satisfy in place. Limit outstanding fragments
// so repeated random seeks cannot grow the extent list without bound.
func (flight *assetFlight) prioritizeLocked(off int64) {
	const minJump = 256 << 10
	if len(flight.ranges) >= 32 {
		return
	}
	if flight.interrupt == nil {
		if off >= minJump {
			flight.next = off
		}
		return
	}
	active := flight.request
	if off >= active.start && off < active.end && off-active.start < minJump {
		return
	}
	flight.next = off
	flight.interrupt()
}

// publishLocked inserts one disjoint write, joining adjacent extents. All
// writes are serialized by fill, including reads returned during cancellation.
func (flight *assetFlight) publishLocked(start, end int64) {
	i := 0
	for i < len(flight.ranges) && flight.ranges[i].end < start {
		i++
	}
	j := i
	for j < len(flight.ranges) && flight.ranges[j].start <= end {
		start = min(start, flight.ranges[j].start)
		end = max(end, flight.ranges[j].end)
		j++
	}
	flight.ranges = slices.Replace(flight.ranges, i, j, byteSpan{start, end})
	flight.signalLocked()
}

type flightWriter struct {
	flight *assetFlight
	file   io.WriterAt
	offset int64
}

func (w *flightWriter) Write(p []byte) (int, error) {
	if err := w.flight.pace(len(p)); err != nil {
		return 0, err
	}
	n, err := w.file.WriteAt(p, w.offset)
	if n > 0 {
		w.flight.feed.mu.Lock()
		w.flight.publishLocked(w.offset, w.offset+int64(n))
		w.offset += int64(n)
		w.flight.request.start = w.offset
		w.flight.feed.mu.Unlock()
	}
	return n, err
}

func (flight *assetFlight) fill(dst io.WriterAt, prefix int64) error {
	f := flight.feed
	// Recovered bytes aren't trusted until the final digest matches. They
	// are a gap-search boundary only, never a readable extent. A damaged
	// resume may re-enter once from zero, discarding all earlier ranges.
	f.mu.Lock()
	if len(flight.ranges) > 0 {
		flight.ranges = nil
		flight.next = 0
	}
	f.mu.Unlock()
	meta, err := f.source.HeadArtifact(flight.ctx, flight.asset.SHA256)
	if err != nil {
		return err
	}
	if meta.Size != flight.asset.Bytes || meta.ETag == "" {
		return ErrReleaseBinding
	}
	flight.etag = meta.ETag
	for flight.ctx.Err() == nil {
		f.mu.Lock()
		span := flight.gapLocked(max(prefix, flight.next))
		if span.start == span.end && flight.next > prefix {
			span = flight.gapLocked(prefix)
		}
		if span.start == span.end {
			f.mu.Unlock()
			return nil
		}
		ctx, cancel := context.WithCancel(flight.ctx)
		flight.next, flight.request, flight.interrupt = 0, span, cancel
		f.mu.Unlock()

		body, err := f.fetch(ctx, flight.asset, span, meta.ETag)
		if err == nil {
			_, err = io.CopyN(&flightWriter{flight, dst, span.start}, body, span.end-span.start)
			body.Close()
		}
		f.mu.Lock()
		interrupted := ctx.Err() != nil
		flight.interrupt = nil
		f.mu.Unlock()
		cancel()
		if err != nil && (!interrupted || accessDenied(err)) {
			return err
		}
	}
	return flight.ctx.Err()
}
