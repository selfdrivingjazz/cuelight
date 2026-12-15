//go:build !linux

package importer

import (
	"context"
	"io"
	"os"
)

// Never run an extractor without the required OS sandbox.
func (worker) run(context.Context, int, io.Reader, io.Writer, io.Writer, string, ...string) error {
	return errSandbox
}

func (worker) openVideo() (*os.File, error) { return nil, errSandbox }
