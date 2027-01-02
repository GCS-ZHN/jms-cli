package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/runtime"
)

type forwardOptions struct {
	locals         []string
	account        string
	protocol       string
	foreground     bool
	jsonOut        bool
	all            bool
	localSelector  string
	maxConnections int
}

// newForwardCommand builds the `forward` management group. Listeners belong
// to the selected tunnel owner; the CLI only creates, lists and removes them.
func newForwardCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	group := &cobra.Command{
		Use:   "forward",
		Short: "Forward local TCP ports through a reusable tunnel to asset services",
		Long: `Manage persistent local TCP listeners owned by a per-target tunnel owner
(` + "`forward up`" + ` starts one when needed).

A mapping ` + "`[bind:]local_port:target_host:target_port`" + ` connects a local
TCP port to a service reachable from the tunnel's asset. target_host is
resolved and connected from the asset; 127.0.0.1 means the asset itself.
Listeners default to 127.0.0.1. A non-loopback bind must be explicit and is
shown as exposed. Local TCP listeners have no application-level authentication.

The owner holds the listeners after the CLI exits. Removing a mapping closes
its listener and active connections. ` + "`tunnel down`" + ` also stops all of the
owner's listeners.

A healthy tunnel forwards every accepted connection over its established
helper link without rechecking JumpServer permissions. The bound asset is
validated only when the tunnel link is established or rebuilt.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usagef("unknown forward subcommand %q", args[0])
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	group.AddCommand(
		newForwardUpCommand(deps, rootOpts),
		newForwardStatusCommand(deps, rootOpts),
		newForwardDownCommand(deps, rootOpts),
	)
	return group
}

func newForwardUpCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &forwardOptions{maxConnections: runtime.DefaultForwardMaxConnections}
	cmd := &cobra.Command{
		Use:   "up -L [bind:]local_port:target_host:target_port [flags] <asset>[@<server>]",
		Short: "Add local port listeners to a tunnel owner",
		Args:  exactlyOneTunnelTarget("forward up"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.maxConnections < 1 || opts.maxConnections > runtime.MaxForwardMaxConnections {
				return usagef("invalid --max-connections %d: must be between 1 and %d",
					opts.maxConnections, runtime.MaxForwardMaxConnections)
			}
			if len(opts.locals) == 0 {
				return usagef("forward up requires at least one -L mapping")
			}
			specs, err := parseForwardSpecs(opts.locals, opts.maxConnections)
			if err != nil {
				return usagef("%v", err)
			}
			client, err := findOrStartTunnel(cmd.Context(), deps, rootOpts.configPath, args[0], tunnelStart{
				Account: opts.account, Protocol: opts.protocol,
				Required: rpc.Capabilities(), IdleTimeout: runtime.DefaultIdleTimeout,
				Interactive: true,
			})
			if err != nil {
				return err
			}
			if opts.foreground {
				ctx, stop := interactiveContext(cmd.Context(), nil)
				defer stop()
				attachment, mappings, err := client.ForwardAttach(ctx, specs)
				if err != nil {
					return fmt.Errorf("configure foreground forwarding: %w", err)
				}
				if err := printForwardMappings(cmd.Context(), deps.Stdout, client, mappings); err != nil {
					_ = attachment.Close()
					return err
				}
				_, _ = fmt.Fprintln(deps.Stdout, "Foreground forwarding is active. Press Ctrl+C to stop.")
				select {
				case <-ctx.Done():
					_ = attachment.Close()
					return nil
				case <-attachment.Done():
					if ctx.Err() != nil {
						return nil
					}
					return fmt.Errorf("foreground forwarding ended because its tunnel owner stopped")
				}
			}
			mappings, err := client.ForwardAdd(cmd.Context(), specs)
			if err != nil {
				return fmt.Errorf("configure forwarding: %w", err)
			}
			if err := printForwardMappings(cmd.Context(), deps.Stdout, client, mappings); err != nil {
				return err
			}
			_, err = fmt.Fprintln(deps.Stdout, "Listeners remain active after this command exits. Use 'jms forward down' or 'jms tunnel down' to stop them.")
			return err
		},
	}
	cmd.Flags().StringArrayVarP(&opts.locals, "local", "L", nil,
		"repeatable [bind:]local_port:target_host:target_port mapping")
	cmd.Flags().StringVar(&opts.account, "account", "", "account alias for target lookup")
	cmd.Flags().StringVar(&opts.protocol, "protocol", "", "asset protocol override (must resolve to ssh)")
	cmd.Flags().BoolVar(&opts.foreground, "foreground", false,
		"remove these mappings and close their connections when this command exits")
	cmd.Flags().IntVar(&opts.maxConnections, "max-connections", runtime.DefaultForwardMaxConnections,
		fmt.Sprintf("maximum concurrent connections accepted by each mapping (1-%d)", runtime.MaxForwardMaxConnections))
	return cmd
}

func newForwardStatusCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &forwardOptions{}
	cmd := &cobra.Command{
		Use:   "status [target]",
		Short: "Show TCP listeners owned by tunnel owners",
		Long: `Show forwarding mappings for one tunnel or for every compatible tunnel.

This is a local query. It does not log in, create an asset session or change a
listener. Non-loopback listeners are marked because they are reachable without
the owner-only local control endpoint.

Live load, payload rates and connection-open latency are sampled by the owner.
Open latency includes link rebuild and target TCP setup, but not application
data or first-byte time. Rates cover a recent 5-second window; latency covers
at most 60 seconds. This query reads only the current in-memory snapshot and
does not itself probe or contact the asset.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				if err := rejectSelectorsWithoutTarget("forward status", cmd); err != nil {
					return err
				}
			}
			owners, err := forwardOwners(cmd.Context(), deps, rootOpts.configPath, args, opts.account, opts.protocol, false)
			if err != nil {
				return err
			}
			views := make([]forwardOwnerView, 0, len(owners))
			for _, owner := range owners {
				mappings, telemetry, err := owner.client.ForwardListWithTelemetry(cmd.Context())
				if err != nil {
					return fmt.Errorf("list forwarding for %s: %w", owner.status.Target.AssetName, err)
				}
				if len(mappings) == 0 {
					continue
				}
				byID := make(map[string]*runtime.ForwardTelemetry, len(telemetry))
				for _, item := range telemetry {
					byID[item.ID] = item.Telemetry
				}
				mappingViews := make([]forwardMappingView, 0, len(mappings))
				for _, mapping := range mappings {
					view := forwardMappingView{ForwardMapping: mapping}
					if stats := byID[mapping.ID]; stats != nil {
						view.Telemetry = stats
					}
					mappingViews = append(mappingViews, view)
				}
				views = append(views, forwardOwnerView{
					Asset: owner.status.Target.AssetName, Server: owner.status.Target.Server.Name,
					Account: owner.status.Target.Account, Protocol: owner.status.Target.Protocol,
					PID: owner.status.PID, Mappings: mappingViews,
				})
			}
			if opts.jsonOut {
				return writeJSON(deps.Stdout, views)
			}
			if len(views) == 0 {
				_, err := fmt.Fprintln(deps.Stdout, "No active port forwards.")
				return err
			}
			for i, view := range views {
				if i > 0 {
					_, _ = fmt.Fprintln(deps.Stdout)
				}
				if err := printForwardOwner(deps.Stdout, view, true); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.account, "account", "", "account alias used to choose an ambiguous tunnel (requires a target)")
	cmd.Flags().StringVar(&opts.protocol, "protocol", "", "protocol used to choose an ambiguous tunnel (requires a target)")
	cmd.Flags().BoolVar(&opts.jsonOut, "json", false, "emit status as JSON")
	return cmd
}

func newForwardDownCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &forwardOptions{}
	cmd := &cobra.Command{
		Use:   "down [--local ADDR:PORT] TARGET | --all",
		Short: "Remove forwarding mappings (one, a target's, or all)",
		Long: `Remove forwarding mappings from persistent tunnel owners. One of three modes
is selected:

  --local ADDR:PORT TARGET   remove one mapping; other mappings stay
  TARGET                     remove every mapping on that target's owner
  --all                      remove every mapping on every compatible owner

TARGET is required with --local and is rejected with --all. A bare TARGET
without --local removes every mapping on that target's owner; this closes the
listeners and active connections of all of them. Use --local to remove only
one mapping.

This does not stop the tunnel owner. The owner returns to its normal idle
timeout after its last mapping is removed. --local selects by the exact local
address and port shown by "jms forward status" after bind normalization (not
the original -L mapping spelling).

--account and --protocol only disambiguate tunnel owners for TARGET and
cannot be combined with --all. With --all, if any live owner is incompatible,
the command fails and removes no mappings at all.

Examples:
  jms forward down --local 127.0.0.1:8080 web-01@prod
  jms forward down web-01@prod
  jms forward down --all`,
		Args:                  cobra.MaximumNArgs(1),
		DisableFlagsInUseLine: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.all && len(args) > 0 {
				return usagef("forward down accepts either a target or --all, not both")
			}
			if opts.all && opts.localSelector != "" {
				return usagef("--local cannot be combined with --all")
			}
			if opts.all {
				if err := rejectSelectorsWithAll("forward down", cmd); err != nil {
					return err
				}
			}
			if !opts.all && len(args) == 0 {
				if opts.localSelector != "" {
					return usagef("forward down: --local requires a target")
				}
				if err := rejectSelectorsWithoutTarget("forward down", cmd); err != nil {
					return err
				}
				return usagef("forward down requires a target or --all")
			}
			selector := ""
			if opts.localSelector != "" {
				var err error
				selector, err = normalizeLocalSelector(opts.localSelector)
				if err != nil {
					return usagef("%v", err)
				}
			}
			owners, err := forwardOwners(cmd.Context(), deps, rootOpts.configPath, args, opts.account, opts.protocol, opts.all)
			if err != nil {
				return err
			}
			removed := 0
			for _, owner := range owners {
				before, err := owner.client.ForwardList(cmd.Context())
				if err != nil {
					return fmt.Errorf("list forwarding before removal: %w", err)
				}
				var ids []string
				if selector != "" {
					for _, mapping := range before {
						if net.JoinHostPort(mapping.Bind, strconv.Itoa(mapping.LocalPort)) == selector {
							ids = append(ids, mapping.ID)
						}
					}
					if len(ids) == 0 {
						continue
					}
				}
				mappings, err := owner.client.ForwardRemove(cmd.Context(), ids, removeAllForwardMappings(opts.all, selector))
				if err != nil {
					return fmt.Errorf("remove forwarding for %s: %w", owner.status.Target.AssetName, err)
				}
				removed += len(before) - len(mappings)
			}
			_, err = fmt.Fprintf(deps.Stdout, "Removed %d forwarding mapping(s).\n", removed)
			return err
		},
	}
	cmd.Flags().BoolVar(&opts.all, "all", false,
		"remove every mapping on all compatible owners; fails if any owner is incompatible")
	cmd.Flags().StringVar(&opts.localSelector, "local", "",
		"remove one mapping by effective local address:port from 'forward status' (requires a target)")
	cmd.Flags().StringVar(&opts.account, "account", "",
		"account alias used to choose an ambiguous tunnel (requires a target; cannot be combined with --all)")
	cmd.Flags().StringVar(&opts.protocol, "protocol", "",
		"protocol used to choose an ambiguous tunnel (requires a target; cannot be combined with --all)")
	return cmd
}

// removeAllForwardMappings selects whole-owner removal when --all was given
// or when a target-scoped down has no --local selector. The --all flag also
// controls owner selection, but it is not required for target-scoped removal.
func removeAllForwardMappings(all bool, selector string) bool {
	return all || selector == ""
}

type forwardOwner struct {
	client *runtime.Client
	status runtime.Status
}

// forwardOwners resolves the selected compatible owners. With no target it
// scans local owners without logging in; with all=true every owner must be
// compatible so a bulk removal never falsely reports success for an owner it
// could not inspect.
func forwardOwners(ctx context.Context, deps Deps, configPath string, args []string, account, protocol string, all bool) ([]forwardOwner, error) {
	manager := tunnelManager(deps)
	if len(args) == 0 {
		statuses, err := manager.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("list tunnels: %w", err)
		}
		owners := make([]forwardOwner, 0, len(statuses))
		for _, status := range statuses {
			if !status.Compatible {
				if all {
					return nil, fmt.Errorf("cannot manage forwarding on incompatible tunnel for %s; use a matching build or wait for it to exit", status.Target.AssetName)
				}
				continue
			}
			client, err := manager.Find(ctx, runtime.Query{
				Server: status.Target.Server, AssetName: status.Target.AssetName,
				Account: status.Target.Account, Protocol: status.Target.Protocol,
				BuildInfo: manager.BuildInfo,
			})
			if err != nil {
				return nil, fmt.Errorf("find tunnel for %s: %w", status.Target.AssetName, err)
			}
			owners = append(owners, forwardOwner{client: client, status: status})
		}
		return owners, nil
	}
	if len(args[0]) == 0 {
		return nil, usagef("forward target must not be empty")
	}
	store, err := openStore(deps, configPath)
	if err != nil {
		return nil, err
	}
	target := ParseTarget(args[0])
	if target.Asset == "" {
		return nil, usagef("forward target must not be empty")
	}
	meta, err := metadataServer(store, target.Server)
	if err != nil {
		return nil, err
	}
	client, err := manager.Find(ctx, runtime.Query{
		Server: serverIdentity(meta), AssetName: target.Asset,
		Account: account, Protocol: protocol, BuildInfo: manager.BuildInfo,
	})
	if err != nil {
		if errors.Is(err, runtime.ErrNotFound) {
			return nil, fmt.Errorf("no tunnel owner for %s (start one with 'jms tunnel up' or 'jms forward up'): %w", args[0], err)
		}
		return nil, fmt.Errorf("find tunnel for %s: %w", args[0], err)
	}
	status, err := client.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("query tunnel status: %w", err)
	}
	return []forwardOwner{{client: client, status: status}}, nil
}

func parseForwardSpecs(values []string, maxConnections int) ([]runtime.ForwardSpec, error) {
	specs := make([]runtime.ForwardSpec, 0, len(values))
	for _, raw := range values {
		tokens, err := splitForwardMapping(raw)
		if err != nil {
			return nil, err
		}
		var bind string
		offset := 0
		if len(tokens) == 4 {
			bind = tokens[0]
			offset = 1
		} else if len(tokens) != 3 {
			return nil, fmt.Errorf("mapping %q must be [bind:]local_port:target_host:target_port", raw)
		}
		localPort, err := parseForwardPort(tokens[offset], true)
		if err != nil {
			return nil, fmt.Errorf("mapping %q: %w", raw, err)
		}
		targetPort, err := parseForwardPort(tokens[offset+2], false)
		if err != nil {
			return nil, fmt.Errorf("mapping %q: %w", raw, err)
		}
		targetHost := tokens[offset+1]
		if targetHost == "" {
			return nil, fmt.Errorf("mapping %q has an empty target host", raw)
		}
		spec, err := runtime.NormalizeForwardSpec(runtime.ForwardSpec{
			Bind: bind, LocalPort: localPort, TargetHost: targetHost,
			TargetPort: targetPort, MaxConnections: maxConnections,
		})
		if err != nil {
			return nil, fmt.Errorf("mapping %q: %w", raw, err)
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

// splitForwardMapping splits on colons outside brackets. Bracketed IPv6
// literals become ordinary tokens; the brackets are required in the CLI
// grammar because colons already separate mapping fields.
func splitForwardMapping(raw string) ([]string, error) {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return nil, fmt.Errorf("mapping %q contains whitespace or is empty", raw)
	}
	var tokens []string
	var b strings.Builder
	inBracket := false
	for _, r := range raw {
		switch r {
		case '[':
			if inBracket || b.Len() > 0 {
				return nil, fmt.Errorf("mapping %q has misplaced '['", raw)
			}
			inBracket = true
		case ']':
			if !inBracket || b.Len() == 0 {
				return nil, fmt.Errorf("mapping %q has misplaced ']'", raw)
			}
			inBracket = false
		case ':':
			if inBracket {
				b.WriteRune(r)
				continue
			}
			if b.Len() == 0 {
				return nil, fmt.Errorf("mapping %q has an empty field", raw)
			}
			tokens = append(tokens, b.String())
			b.Reset()
		default:
			b.WriteRune(r)
		}
	}
	if inBracket || b.Len() == 0 {
		return nil, fmt.Errorf("mapping %q has an unclosed bracket or empty field", raw)
	}
	tokens = append(tokens, b.String())
	return tokens, nil
}

func parseForwardPort(raw string, allowZero bool) (int, error) {
	if raw == "" {
		return 0, fmt.Errorf("port is empty")
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("port %q must be numeric", raw)
		}
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port > 65535 || (!allowZero && port == 0) || (allowZero && port < 0) {
		return 0, fmt.Errorf("port %q is out of range", raw)
	}
	return port, nil
}

func normalizeLocalSelector(raw string) (string, error) {
	host, portStr, err := net.SplitHostPort(raw)
	if err != nil {
		return "", fmt.Errorf("invalid --local %q: %w", raw, err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return "", fmt.Errorf("invalid --local %q: host must be an IP literal or localhost", raw)
	}
	port, err := parseForwardPort(portStr, false)
	if err != nil {
		return "", fmt.Errorf("invalid --local %q: %w", raw, err)
	}
	return net.JoinHostPort(addr.String(), strconv.Itoa(port)), nil
}

type forwardOwnerView struct {
	Asset    string               `json:"asset"`
	Server   string               `json:"server"`
	Account  string               `json:"account"`
	Protocol string               `json:"protocol"`
	PID      int                  `json:"pid"`
	Mappings []forwardMappingView `json:"mappings"`
}

type forwardMappingView struct {
	runtime.ForwardMapping
	Telemetry *runtime.ForwardTelemetry `json:"telemetry,omitempty"`
}

func printForwardOwner(w io.Writer, view forwardOwnerView, showTelemetry bool) error {
	if _, err := fmt.Fprintf(w, "%s@%s account=%s protocol=%s owner_pid=%d\n",
		view.Asset, view.Server, view.Account, view.Protocol, view.PID); err != nil {
		return err
	}
	for _, mapping := range view.Mappings {
		local := net.JoinHostPort(mapping.Bind, strconv.Itoa(mapping.LocalPort))
		remote := net.JoinHostPort(mapping.TargetHost, strconv.Itoa(mapping.TargetPort))
		scope := ""
		if mapping.Foreground {
			scope = " foreground"
		}
		exposed := ""
		if mapping.Exposed {
			exposed = " EXPOSED-on-non-loopback"
		}
		if _, err := fmt.Fprintf(w, "  %s %s -> %s active=%d max=%d%s%s\n",
			mapping.ID, local, remote, mapping.Active, mapping.MaxConnections, scope, exposed); err != nil {
			return err
		}
		if showTelemetry {
			if mapping.Telemetry == nil {
				if _, err := fmt.Fprintln(w, "    telemetry: unavailable (owner does not report load/latency)"); err != nil {
					return err
				}
				continue
			}
			stats := mapping.Telemetry
			if _, err := fmt.Fprintf(w, "    load: peak_active=%d accepted_total=%d\n",
				stats.PeakActive, stats.Accepted); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "    traffic: out(local->asset)=%s in(asset->local)=%s (window=%s age=%s) total_out=%s total_in=%s\n",
				formatByteRate(stats.Traffic.OutBytesPerSecond),
				formatByteRate(stats.Traffic.InBytesPerSecond),
				formatSeconds(stats.Traffic.RateWindowSeconds),
				formatSeconds(stats.Traffic.SampleAgeSeconds),
				formatByteCount(stats.Traffic.OutBytesTotal),
				formatByteCount(stats.Traffic.InBytesTotal)); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "    latency: %s\n", formatLatency("open", stats.Open)); err != nil {
				return err
			}
		}
	}
	for _, mapping := range view.Mappings {
		if mapping.Exposed {
			if _, err := fmt.Fprintln(w, "  WARNING: a non-loopback listener is reachable without owner-socket authentication."); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

func printForwardMappings(ctx context.Context, w io.Writer, client *runtime.Client, mappings []runtime.ForwardMapping) error {
	status, err := client.Status(ctx)
	if err != nil {
		return fmt.Errorf("query tunnel status: %w", err)
	}
	mappingViews := make([]forwardMappingView, 0, len(mappings))
	for _, mapping := range mappings {
		mappingViews = append(mappingViews, forwardMappingView{ForwardMapping: mapping})
	}
	return printForwardOwner(w, forwardOwnerView{
		Asset: status.Target.AssetName, Server: status.Target.Server.Name,
		Account: status.Target.Account, Protocol: status.Target.Protocol,
		PID: status.PID, Mappings: mappingViews,
	}, false)
}
