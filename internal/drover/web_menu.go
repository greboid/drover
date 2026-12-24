package drover

import (
	"slices"
	"strings"
)

// actionHints describe what actions do, by what they act on and their key.
var actionHints = map[string]string{
	"stack refresh":         "Pull from git and bring this stack in line with it",
	"stack maintenance on":  "Pause automatic changes and problem reports",
	"stack maintenance off": "Resume automatic changes and problem reports",
	"stack apply":           "Start it, recreating containers whose config changed",
	"stack update":          "Pull newer images and recreate containers",
	"stack start":           "Start it, and end being held stopped",
	"stack restart":         "Restart containers without recreating them",
	"stack rollback":        "Go back to the images the last update replaced",
	"stack stop":            "Stop it, and keep it stopped until it is started",
	"stack rename":          "Rename it and its volumes, and commit the new name",
	"stack dns":             "Update its DNS records to the node it runs on",
	"stack move":            "Copy its volumes there and run it there instead",
	"stack resume":          "Continue the interrupted move",
	"stack abort":           "Return to the node it was moving from",
	"stack recover":         "Start it there without the data of the node that is down",
	"stack adopt":           "Register it on that node and start it",

	"node refresh":         "Pull from git and bring this node in line with it",
	"node maintenance on":  "Pause automatic changes and problem reports here",
	"node maintenance off": "Resume automatic changes and problem reports here",
	"node reset-checkout":  "Discard local edits to the stacks repository here",
	"node apply":           "Start every stack that runs here",
	"node update":          "Pull newer images for every stack here",
	"node start":           "Start every stack here, including stopped ones",
	"node stop":            "Stop every stack here until they are started",
	"node dns":             "Update the DNS records of the stacks here",
	"node drain":           "Move every single-node stack to other nodes",
	"node undrain":         "Move back the stacks a drain moved away",

	"cluster refresh": "Pull from git and bring every node in line with it",
	"cluster apply":   "Start every stack where it runs",
	"cluster update":  "Pull newer images for every stack",
	"cluster resume":  "Continue every interrupted move",
	"cluster dns":     "Update every stack's DNS records to where it runs",

	"volume chmod":   "Change the permissions of everything in the volume",
	"volume chown":   "Change the owner of everything in the volume",
	"volume clear":   "Delete the volume's contents",
	"volume restore": "Replace the volume's data with a snapshot",
}

// actionHint describes a, or returns "" where its label says enough.
func actionHint(a action) string {
	if len(a.Args) == 0 {
		return ""
	}
	on := a.Args[0]
	switch on {
	case "stack", "node":
		// An action on part of a stack or node names the part third.
		if len(a.Args) > 3 && slices.Contains([]string{"service", "job", "volume", "network", "key"}, a.Args[2]) {
			on = a.Args[2]
		} else if a.Key == "adopt" {
			on = "stack"
		}
	case "move", "abort", "recover":
		on = "stack"
	case "resume":
		if on = "stack"; len(a.Args) == 1 {
			on = "cluster"
		}
	default:
		on = "cluster"
	}
	key := on + " " + a.Key
	if a.Key == "maintenance" {
		key += " " + a.Args[len(a.Args)-1]
	}
	return actionHints[key]
}

// Safe lists the menu's actions that apply everywhere and discard nothing.
func (m *webActions) Safe() []webAction {
	return m.pick(func(a webAction) bool { return !a.OneNode && !a.Danger })
}

// Risky lists the menu's actions that stop something or discard data.
func (m *webActions) Risky() []webAction {
	return m.pick(func(a webAction) bool { return !a.OneNode && a.Danger })
}

// PerNode lists the actions limited to one of several nodes.
func (m *webActions) PerNode() []webAction {
	return m.pick(func(a webAction) bool { return a.OneNode })
}

// NodeCount is how many nodes PerNode's actions choose between; they are listed
// by action, then node.
func (m *webActions) NodeCount() int {
	n, first := 0, ""
	for _, a := range m.PerNode() {
		verb, _, _ := strings.Cut(a.Label, " on ")
		if n > 0 && verb != first {
			break
		}
		first = verb
		n++
	}
	return n
}

func (m *webActions) pick(want func(webAction) bool) []webAction {
	var out []webAction
	for _, a := range m.More {
		if want(a) {
			out = append(out, a)
		}
	}
	return out
}

// webStackNav is the row of tabs shared by a stack's page and its networks and
// backups pages. At is the stack's page, or "" on that page itself.
type webStackNav struct {
	At, Active                string
	Services, Jobs            int
	NetworksHref, BackupsHref string
}

func stackNavOf(d *webStackDetail, v webView) *webStackNav {
	n := &webStackNav{Active: "services", Services: len(d.Services), Jobs: len(d.Jobs), NetworksHref: d.NetworksHref, BackupsHref: d.BackupsHref}
	switch v.view {
	case viewNetworks:
		n.Active, n.NetworksHref = "networks", v.path()
	case viewBackups:
		n.Active, n.BackupsHref = "backups", v.path()
	default:
		return n
	}
	n.At = webView{view: viewStack, stack: v.stack}.path()
	return n
}

func addServicePages(services []webService) {
	for _, svc := range services {
		if svc.Actions == nil || !slices.ContainsFunc(svc.Containers, func(c webContainer) bool { return c.Node != "" }) {
			continue
		}
		svc.Actions.Pages = []webLink{
			{Display: "Run a command", Href: svc.Href + "#command", Title: "Run a command in the container and show its output"},
			{Display: "Copy files", Href: svc.Href + "#files", Title: "Download files from the container or upload one"},
		}
	}
}

// Shared reports whether the service has a row for each of several containers,
// so that its actions belong to none of them.
func (s webService) Shared() bool { return len(s.Containers) > 1 }
