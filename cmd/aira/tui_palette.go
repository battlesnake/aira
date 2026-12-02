package main

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"aira/internal/core"
)

// topSlotColours maps stable top slot indices to distinct terminal colours (wrapping past len).
var topSlotColours = []string{
	"#5fafff", // blue
	"#5fd75f", // green
	"#ff875f", // orange
	"#af87ff", // violet
	"#5fd7d7", // cyan
	"#d7d75f", // yellow
	"#ff5faf", // magenta
	"#87af5f", // olive
}

func topSlotColour(slot int) string {
	if slot < 0 {
		return topColourScopeless
	}
	return topSlotColours[slot%len(topSlotColours)]
}

const (
	topColourScopeless = "#d7af00"
	topColourOutside   = "#6c6c6c"
	topColourQueued    = "#808080"
	topColourMarker    = "#ffffff"
)

type paletteArg struct {
	Spec     core.ArgSpec
	Required bool
}

type paletteEntry struct {
	Verb        string
	Operation   string
	Summary     string
	Safety      core.SafetyClass
	Destructive bool
	Args        []paletteArg
}

func buildPalette(descriptors []core.DispatchDescriptor) []paletteEntry {
	entries := make([]paletteEntry, 0)
	for _, descriptor := range descriptors {
		if len(descriptor.Operations) == 0 {
			if !paletteOperationAdmitted(descriptor.Name, "", descriptor.Safety) {
				continue
			}
			entry := paletteEntry{Verb: descriptor.Name, Summary: descriptor.Summary, Safety: descriptor.Safety, Destructive: descriptor.Destructive}
			for _, arg := range descriptor.Args {
				entry.Args = append(entry.Args, paletteArg{Spec: arg, Required: arg.Required})
			}
			entries = append(entries, entry)
			continue
		}
		byName := make(map[string]core.ArgSpec, len(descriptor.Args))
		for _, arg := range descriptor.Args {
			byName[arg.Name] = arg
		}
		for _, operation := range descriptor.Operations {
			if !paletteOperationAdmitted(descriptor.Name, operation.Name, operation.Safety) {
				continue
			}
			entry := paletteEntry{Verb: descriptor.Name, Operation: operation.Name, Summary: operation.Summary, Safety: operation.Safety, Destructive: operation.Destructive}
			for _, operationArg := range operation.Args {
				spec, ok := byName[operationArg.Name]
				if !ok {
					spec = core.ArgSpec{Name: operationArg.Name, Kind: core.ArgKindString}
				}
				entry.Args = append(entry.Args, paletteArg{Spec: spec, Required: operationArg.Required})
			}
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entryKey(entries[i]) < entryKey(entries[j]) })
	return entries
}

func paletteOperationAdmitted(verb, operation string, safety core.SafetyClass) bool {
	if safety != core.SafetyRead && safety != core.SafetyMutate && safety != core.SafetyLease {
		return false
	}
	if _, route := core.Classify(verb, operation); route != core.RouteDaemon {
		return false
	}
	return verb != "import" && !(verb == "req" && operation == "import") && !(verb == "test-report" && operation == "add")
}

func entryKey(entry paletteEntry) string {
	if entry.Operation == "" {
		return entry.Verb
	}
	return entry.Verb + " " + entry.Operation
}

func parsePaletteRequest(entry paletteEntry, values map[string]string) (core.Request, error) {
	allowed := make(map[string]bool, len(entry.Args))
	for _, arg := range entry.Args {
		allowed[arg.Spec.Name] = true
	}
	for name := range values {
		if !allowed[name] {
			return core.Request{}, fmt.Errorf("E_SELECTOR_INVALID: unknown argument %q", name)
		}
	}
	args := make(map[string]any)
	if entry.Operation != "" {
		switch {
		case entry.Verb == "link" && entry.Operation == "list":
			args["list"] = true
		case entry.Verb == "link" && entry.Operation == "link":
		default:
			args["subverb"] = entry.Operation
		}
	}
	for _, arg := range entry.Args {
		raw := strings.TrimSpace(values[arg.Spec.Name])
		if raw == "" {
			if arg.Required {
				return core.Request{}, fmt.Errorf("E_SELECTOR_INVALID: %s requires %s", entryKey(entry), arg.Spec.Name)
			}
			continue
		}
		switch arg.Spec.Kind {
		case core.ArgKindBool:
			value, err := strconv.ParseBool(raw)
			if err != nil {
				return core.Request{}, fmt.Errorf("E_SELECTOR_INVALID: %s must be true or false", arg.Spec.Name)
			}
			args[arg.Spec.Name] = value
		case core.ArgKindStringList:
			var list []string
			for _, part := range strings.Split(raw, ",") {
				if value := strings.TrimSpace(part); value != "" {
					list = append(list, value)
				}
			}
			args[arg.Spec.Name] = list
		default:
			args[arg.Spec.Name] = raw
		}
	}
	request := core.Request{Verb: entry.Verb, Args: args}
	if _, route := core.ClassifyRequest(request); route != core.RouteDaemon {
		return core.Request{}, fmt.Errorf("E_SELECTOR_INVALID: %s is unavailable in the daemon-routed palette", entryKey(entry))
	}
	return request, nil
}

func containsString(values []string, target string) bool {
	return slices.Contains(values, target)
}
