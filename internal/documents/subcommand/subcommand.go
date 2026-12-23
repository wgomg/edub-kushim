// Package subcommand forks this binary's internal kushim subcommands over temp derivative files: it names
// the child's output in the system temp directory, captures the child's stderr, removes partial output when
// the child fails, and verifies the output file exists before reporting its path.
package subcommand

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Run forks this binary as `kushim <name> --input <inputPath> --output <temp> <extra...>` and returns the
// produced PDF's path: a fresh file under os.TempDir() named <prefix>_<input basename>_<unixnano>.pdf. A
// failing child is reported with its captured stderr in the error and any partial output is removed; a child
// that exits zero without writing its output file is reported as an error too.
func Run(ctx context.Context, name, prefix, inputPath string, extra ...string) (*string, error) {
	base := filepath.Base(inputPath)
	outputName := fmt.Sprintf(
		"%s_%s_%d.pdf",
		prefix,
		strings.TrimSuffix(base, filepath.Ext(base)),
		time.Now().UnixNano(),
	)
	outputPath := filepath.Join(os.TempDir(), outputName)

	args := append([]string{
		name,
		"--input", inputPath,
		"--output", outputPath,
	}, extra...)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(outputPath)
		return nil, fmt.Errorf("%s: %w (stderr: %s)", name, err, stderr.String())
	}

	if _, err := os.Stat(outputPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("%s did not create output file", name)
	}

	return &outputPath, nil
}
