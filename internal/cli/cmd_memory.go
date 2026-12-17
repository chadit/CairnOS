package cli

import (
	"context"
	"flag"
	"strings"
	"text/tabwriter"

	"github.com/chadit/CairnOS/internal/commalist"
	"github.com/chadit/CairnOS/internal/memory"
)

const memoryUsage = "usage: cairnos memory <add|get|rm|search|export|import> [flags]\n"

// defaultImportance matches the memory schema's importance default.
const defaultImportance = 50

// subcmdSearch is the memory search subcommand, unrelated to chat's --search
// flag.
const subcmdSearch = "search"

func (a *App) cmdMemory(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.printErrf("%s", memoryUsage)

		return ExitUsage
	}

	switch args[0] {
	case subcmdAdd:
		return a.cmdMemoryAdd(ctx, args[1:])
	case subcmdGet:
		return a.cmdMemoryGet(ctx, args[1:])
	case subcmdRm:
		return a.cmdMemoryRemove(ctx, args[1:])
	case subcmdSearch:
		return a.cmdMemorySearch(ctx, args[1:])
	case "export":
		return a.cmdMemoryExport(ctx, args[1:])
	case subcmdImport:
		return a.cmdMemoryImport(ctx, args[1:])
	default:
		a.printErrf("unknown memory subcommand %q\n", args[0])
		a.printErrf("%s", memoryUsage)

		return ExitUsage
	}
}

func (a *App) cmdMemoryAdd(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("memory add", flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	scopeFlag := flags.String("scope", "", "entry scope, e.g. global or project:name")
	contentFlag := flags.String("content", "", "entry text")
	importanceFlag := flags.Int("importance", defaultImportance, "0..100 ordering weight")
	tagsFlag := flags.String("tags", "", "comma-separated tags")
	dirFlag := flags.String(flagDir, "", flagDirUsage)

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	if *scopeFlag == "" || *contentFlag == "" {
		a.printErrf("usage: cairnos memory add --scope S --content C [--importance N] [--tags a,b]\n")

		return ExitUsage
	}

	mem, _, code, proceed := openAt(ctx, a, storeCommand{label: "memory add", dir: *dirFlag}, memoryBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(mem)

	entry := &memory.Entry{
		Scope:      *scopeFlag,
		Content:    *contentFlag,
		Importance: *importanceFlag,
		Tags:       commalist.Split(*tagsFlag),
	}

	id, err := mem.Add(ctx, entry)
	if err != nil {
		a.printErrf("memory add: %v\n", err)

		return ExitFailure
	}

	a.printOutf("%s\n", id)

	return ExitOK
}

func (a *App) cmdMemoryGet(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("memory get", flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	dirFlag := flags.String(flagDir, "", flagDirUsage)

	id, code, proceed := parsePositional(flags, args)
	if !proceed {
		return code
	}

	if id == "" {
		a.printErrf("usage: cairnos memory get <id> [--dir D]\n")

		return ExitUsage
	}

	mem, _, code, proceed := openAt(ctx, a, storeCommand{label: "memory get", dir: *dirFlag}, memoryBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(mem)

	entry, err := mem.Get(ctx, id)
	if err != nil {
		a.printErrf("memory get: %v\n", err)

		return ExitFailure
	}

	a.printEntry(&entry)

	return ExitOK
}

func (a *App) cmdMemoryRemove(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("memory rm", flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	dirFlag := flags.String(flagDir, "", flagDirUsage)

	id, code, proceed := parsePositional(flags, args)
	if !proceed {
		return code
	}

	if id == "" {
		a.printErrf("usage: cairnos memory rm <id> [--dir D]\n")

		return ExitUsage
	}

	mem, _, code, proceed := openAt(ctx, a, storeCommand{label: "memory rm", dir: *dirFlag}, memoryBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(mem)

	if err := mem.Delete(ctx, id); err != nil {
		a.printErrf("memory rm: %v\n", err)

		return ExitFailure
	}

	a.printOutf("deleted %s\n", id)

	return ExitOK
}

func (a *App) cmdMemorySearch(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("memory search", flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	textFlag := flags.String("text", "", "text to search for")
	scopeFlag := flags.String("scope", "", "restrict results to one scope")
	dirFlag := flags.String(flagDir, "", flagDirUsage)

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	if *textFlag == "" {
		a.printErrf("usage: cairnos memory search --text T [--scope S] [--dir D]\n")

		return ExitUsage
	}

	mem, _, code, proceed := openAt(ctx, a, storeCommand{label: "memory search", dir: *dirFlag}, memoryBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(mem)

	result, err := mem.Search(ctx, memory.Query{Scope: *scopeFlag, Text: *textFlag, Limit: defaultListLimit})
	if err != nil {
		a.printErrf("memory search: %v\n", err)

		return ExitFailure
	}

	tab := tabwriter.NewWriter(a.stdout, tabMinWidth, 0, tabPadding, ' ', 0)

	a.tabWritef(tab, "ID\tSCOPE\tIMPORTANCE\tCONTENT\n")

	for idx := range result.Entries {
		entry := &result.Entries[idx]

		a.tabWritef(tab, "%s\t%s\t%d\t%s\n",
			entry.ID, entry.Scope, entry.Importance, truncate(entry.Content))
	}

	a.flushTab(tab)

	return ExitOK
}

func (a *App) cmdMemoryExport(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("memory export", flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	outFlag := flags.String("out", "", "directory to write <id>.md files into")
	scopeFlag := flags.String("scope", "", "restrict export to one scope (default all)")
	dirFlag := flags.String(flagDir, "", flagDirUsage)

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	if *outFlag == "" {
		a.printErrf("usage: cairnos memory export --out D [--scope S] [--dir D]\n")

		return ExitUsage
	}

	mem, _, code, proceed := openAt(ctx, a, storeCommand{label: "memory export", dir: *dirFlag}, memoryBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(mem)

	count, err := memory.ExportDir(ctx, mem, *scopeFlag, *outFlag)
	if err != nil {
		a.printErrf("memory export: %v\n", err)

		return ExitFailure
	}

	a.printOutf("exported %d entries to %s\n", count, *outFlag)

	return ExitOK
}

func (a *App) cmdMemoryImport(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("memory import", flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	fromFlag := flags.String("from", "", "directory of <id>.md files to import")
	dirFlag := flags.String(flagDir, "", flagDirUsage)

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	if *fromFlag == "" {
		a.printErrf("usage: cairnos memory import --from D [--dir D]\n")

		return ExitUsage
	}

	mem, _, code, proceed := openAt(ctx, a, storeCommand{label: "memory import", dir: *dirFlag}, memoryBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(mem)

	summary, err := memory.ImportDir(ctx, mem, *fromFlag)
	if err != nil {
		a.printErrf("memory import: %v\n", err)

		return ExitFailure
	}

	a.printOutf("added %d, updated %d, unchanged %d\n", summary.Added, summary.Updated, summary.Unchanged)

	return ExitOK
}

// printEntry renders one memory entry in field: value form.
func (a *App) printEntry(entry *memory.Entry) {
	a.printOutf("ID:         %s\n", entry.ID)
	a.printOutf("Scope:      %s\n", entry.Scope)
	a.printOutf("Importance: %d\n", entry.Importance)
	a.printOutf("Tags:       %s\n", strings.Join(entry.Tags, ", "))
	a.printOutf("Created:    %s\n", formatTableTime(entry.CreatedAt))
	a.printOutf("Updated:    %s\n", formatTableTime(entry.UpdatedAt))
	a.printOutf("Content:    %s\n", entry.Content)
}
