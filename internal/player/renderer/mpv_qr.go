package renderer

import (
	"context"
	"fmt"
	"log"
	"math"
	"strings"

	qrcode "github.com/skip2/go-qrcode"
)

// Keep the QR independent of gallery captions and playlist boundaries. The
// IPC connection owns the overlay, so no token-bearing image is left on disk.
func (m *MPV) setRemoteQR(ctx context.Context, remote *RemoteDescriptor) {
	m.galleryMu.Lock()
	defer m.galleryMu.Unlock()
	if m.qrStop != nil {
		m.qrStop()
		m.qrStop = nil
	}
	if remote == nil || !remote.ShowQR {
		m.setOverlay(ctx, &m.qr, "", 0, 0, 20)
		return
	}
	m.drawRemoteQR(ctx, *remote)
	if m.Remote != nil {
		worker, cancel := context.WithCancel(context.Background())
		m.qrStop = cancel
		go watchRemote(worker, m.Remote, *remote, nil, func(next RemoteDescriptor) error {
			m.galleryMu.Lock()
			defer m.galleryMu.Unlock()
			if worker.Err() == nil {
				m.drawRemoteQR(worker, next)
			}
			return worker.Err()
		}, log.Printf)
	}
}

func (m *MPV) drawRemoteQR(ctx context.Context, remote RemoteDescriptor) {
	if !remote.ShowQR {
		m.setOverlay(ctx, &m.qr, "", 0, 0, 20)
		return
	}
	code, err := qrcode.New(remote.URL, qrcode.Medium)
	if err != nil {
		return
	}
	width, height := 1920, 1080
	if display := m.Display(ctx); display != nil {
		width, height = display.ViewportWidth, display.ViewportHeight
	}
	m.setOverlay(ctx, &m.qr, qrASS(code.Bitmap(), width, height), width, height, 20)
}

// Use integer module edges and a single vector path for all dark runs.
func qrASS(bitmap [][]bool, width, height int) string {
	side := float64(min(width, height))
	margin := int(math.Round(side * 0.022))
	size := max(112, int(math.Round(side*0.14)))
	edge := func(i int) int { return (i*size + len(bitmap)/2) / len(bitmap) }
	var b strings.Builder
	origin := fmt.Sprintf(`{\an7\pos(%d,%d)\bord0\shad0\p1`, width-size-margin, height-size-margin)
	fmt.Fprintf(&b, `%s\1c&HFFFFFF&}m 0 0 l %d 0 %d %d 0 %d`, origin, size, size, size, size)
	b.WriteString("\n" + origin + `\1c&H000000&}`)
	for y, row := range bitmap {
		for x := 0; x < len(row); {
			if !row[x] {
				x++
				continue
			}
			start := x
			for x < len(row) && row[x] {
				x++
			}
			left, right, top, bottom := edge(start), edge(x), edge(y), edge(y+1)
			fmt.Fprintf(&b, "m %d %d l %d %d %d %d %d %d ", left, top, right, top, right, bottom, left, bottom)
		}
	}
	// Keep the caption outside the QR's white quiet zone.
	label := int(math.Round(float64(size) * 0.22))
	left, top := width-size-margin, height-size-margin-label
	fmt.Fprintf(&b, "\n"+`{\an7\pos(%d,%d)\bord0\shad0\p1\1c&H221710&}m 0 0 l %d 0 %d %d 0 %d`, left, top, size, size, label, label)
	fmt.Fprintf(&b, "\n"+`{\an5\pos(%d,%d)\bord0\shad0\1c&HFFFFFF&\b1\fs%d}Remote`, left+size/2, top+label/2, label*4/5)
	return b.String()
}
