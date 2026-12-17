package cli

import (
	"encoding/json"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/chadit/CairnOS/internal/store"
)

// Table layout tuning for tabwriter.
const (
	tabMinWidth = 2
	tabPadding  = 2
)

// outputPreviewLen bounds preview columns so one large action output does
// not wreck the table.
const outputPreviewLen = 48

// tableTimeLayout renders timestamps compactly for table columns.
const tableTimeLayout = "2006-01-02 15:04:05"

// tabWritef writes one table line with the same broken-stream tolerance as
// printOutf.
func (a *App) tabWritef(tab *tabwriter.Writer, format string, args ...any) {
	if _, err := fmt.Fprintf(tab, format, args...); err != nil {
		a.logger.Warn("write table", "error", err)
	}
}

// flushTab flushes a table, logging instead of failing: a flush error means
// the output stream itself is gone.
func (a *App) flushTab(tab *tabwriter.Writer) {
	if err := tab.Flush(); err != nil {
		a.logger.Warn("flush table", "error", err)
	}
}

// writeActionTable renders one row per action with status, cost, and a
// truncated output preview.
func (a *App) writeActionTable(results []*store.ActionResult) {
	tab := tabwriter.NewWriter(a.stdout, tabMinWidth, 0, tabPadding, ' ', 0)

	a.tabWritef(tab, "ACTION\tRUNNER\tSTATUS\tATTEMPT\tCOST\tOUTPUT\tERROR\n")

	for _, result := range results {
		var errText string

		if result.Error != nil {
			errText = result.Error.Code
		}

		var output string

		if result.Output != nil {
			output = truncate(previewValue(result.Output))
		}

		a.tabWritef(tab, "%s\t%s\t%s\t%d\t$%.4f\t%s\t%s\n",
			result.ActionName, result.Runner, result.Status, result.Attempt,
			result.Usage.CostUSD, output, errText)
	}

	a.flushTab(tab)
}

// emptyCellMarker stands in for an absent value in table and detail output, so
// a blank never reads as a misaligned column.
const emptyCellMarker = "-"

// formatTableTime renders a timestamp for a table, with a dash for the zero
// time so "not yet" stays readable. UTC keeps rows comparable with the
// store's own timestamps.
func formatTableTime(value time.Time) string {
	if value.IsZero() {
		return emptyCellMarker
	}

	return value.UTC().Format(tableTimeLayout)
}

// previewValue renders an output for a table cell. A stored map or list prints as
// `map[k:v]` under %v, so anything but a string goes through JSON to stay readable.
func previewValue(value any) string {
	if text, isText := value.(string); isText {
		return text
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%v", value)
	}

	return string(encoded)
}

// truncate caps text at outputPreviewLen bytes for preview columns.
func truncate(text string) string {
	if len(text) <= outputPreviewLen {
		return text
	}

	return text[:outputPreviewLen] + "..."
}
