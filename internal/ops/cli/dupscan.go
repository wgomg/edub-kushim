package cli

import (
	"fmt"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/documents/dupscan"
	"github.com/wgomg/edub-kushim/internal/ops/container"
	"github.com/wgomg/edub-kushim/internal/ops/flags"
	"github.com/wgomg/edub-kushim/internal/types"
)

const dupScanHelpText = "Usage: kushim dupscan --from-batch <id> --exec-token <id>\n\n" +
	"  Scan the live documents for content-similar duplicates: stream every\n" +
	"  document with extracted text, propose candidate pairs by MinHash/LSH\n" +
	"  banding and exact checksum/text-hash identity, verify them against exact\n" +
	"  shingle Jaccard, and record scored pairs for review.\n\n" +
	"  Runs one queued sweep task; the scheduler, 'kushim batch create dupscan'\n" +
	"  and the duplicates API are its producers.\n" +
	"  --from-batch <id>  execute one claimed batch (dispatcher and 'kushim batch run' contract)\n" +
	"  --exec-token <id>  execution token passed with --from-batch"

// dupScanHandler executes one queued duplicate-sweep batch. There is no direct mode: a sweep reads the
// whole corpus and writes pairs, so it only runs through the queue contract that claims the maintenance lock.
func dupScanHandler(c *container.Container, args []string) error {
	fp := flags.NewFlagParser(args)
	if fp.Help(dupScanHelpText) {
		return nil
	}

	var batchID, execTokenParam string
	if err := fp.String("--from-batch", &batchID); err != nil {
		return err
	}
	if err := fp.String("--exec-token", &execTokenParam); err != nil {
		return err
	}
	if rest := fp.Rest(); len(rest) > 0 {
		return fmt.Errorf("unknown flag(s): %v", rest)
	}

	batchID, execTokenParam, err := resolveBatchSelection(batchID, execTokenParam)
	if err != nil {
		return err
	}
	if batchID == "" {
		return fmt.Errorf("dupscan runs one queued sweep: enqueue it with 'kushim batch create dupscan'")
	}

	client, err := c.GetClient()
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	handler := dupscan.NewTaskHandler(
		func() *config.Config { return c.GetConfig() },
		c.GetLogger(),
		client,
	)
	return runSingleTypeBatch(c, batchID, execTokenParam, types.Task.Type.DupScan, handler)
}
