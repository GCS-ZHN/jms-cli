package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/GCS-ZHN/jms-cli/internal/buildinfo"
	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/rpc"
	"github.com/GCS-ZHN/jms-cli/internal/tunnel/runtime"
)

const (
	// defaultServeCommand is the asset helper name looked up in the asset
	// account's login PATH. Deployments with another path use
	// `jms tunnel up --serve-command PATH`.
	defaultServeCommand = "jms"
	// tunnelHelperMaxConnections leaves room for parallel SFTP clients and
	// their verification/merge exec commands on one helper.
	tunnelHelperMaxConnections = 64
)

// tunnelOptions holds flags shared by `tunnel up`/`status`/`down`.
type tunnelOptions struct {
	account      string
	protocol     string
	jsonOut      bool
	all          bool
	serveCommand string
	sftpServer   string
	stdinWindow  string
	idleTimeout  time.Duration
}

// tunnelStart controls owner creation from a command invocation.
type tunnelStart struct {
	Account      string
	Protocol     string
	ServeCommand string
	SFTPPath     string
	StdinWindow  int
	Required     []string
	IdleTimeout  time.Duration
	DisableIdle  bool
	// Interactive permits an MFA prompt through deps.Stdin. Commands whose
	// stdin is protocol data (ssh-pipe) must leave this false.
	Interactive bool
}

// tunnelManager returns the production manager for this build. The daemon is
// detached from the caller's standard streams: inheriting the CLI's stderr
// pipe would keep a caller that captures output waiting until the daemon
// exits. The daemon therefore owns no parent stderr writer and never writes
// credentials to diagnostics.
func tunnelManager(deps Deps) *runtime.Manager {
	return &runtime.Manager{
		BuildInfo: buildinfo.Current(buildVersion()),
	}
}

// metadataServer loads only non-secret server metadata. Unlike resolveServer
// it never resolves credentials or touches the keyring, so an existing tunnel
// can be found without any JumpServer API activity.
func metadataServer(store *config.Store, alias string) (config.Server, error) {
	cfg, err := store.Load()
	if err != nil {
		return config.Server{}, fmt.Errorf("load server metadata: %w", err)
	}
	if alias == "" {
		if cfg.Default == "" {
			return config.Server{}, fmt.Errorf(
				"no default server is configured in %s; add one with 'jms config add <alias>'",
				store.Path())
		}
		alias = cfg.Default
	}
	server, ok := cfg.Servers[alias]
	if !ok {
		return config.Server{}, fmt.Errorf("unknown server alias %q in %s", alias, store.Path())
	}
	return server, nil
}

// serverIdentity returns the non-secret identity used to match local owners.
func serverIdentity(server config.Server) runtime.ServerIdentity {
	return runtime.ServerIdentity{ID: server.ID, Name: server.Name, BaseURL: server.BaseURL()}
}

// helperConfig builds the command and expected identity for the asset helper.
// The build must match this binary exactly; protocol version is checked
// separately by the runtime/helper startup handshake.
func helperConfig(serveCommand, sftpServer string, required []string, stdinWindow int) runtime.HelperConfig {
	if strings.TrimSpace(serveCommand) == "" {
		serveCommand = defaultServeCommand
	}
	if stdinWindow == 0 {
		stdinWindow = rpc.DefaultStdinWindow
	}
	args := []string{
		"serve",
		"--listen", "127.0.0.1:0",
		"--protocol", strconv.Itoa(rpc.ProtocolVersion),
		"--max-connections", strconv.Itoa(tunnelHelperMaxConnections),
		"--stdin-window", strconv.Itoa(stdinWindow),
	}
	if sftpServer != "" {
		args = append(args, "--sftp-server", sftpServer)
	}
	caps := append([]string(nil), required...)
	sort.Strings(caps)
	return runtime.HelperConfig{
		Command:              serveCommand,
		Args:                 args,
		BuildInfo:            buildinfo.Current(buildVersion()),
		Protocol:             rpc.ProtocolVersion,
		RequiredCapabilities: caps,
	}
}

// tunnelLogin performs the normal login for one tunnel command. Interactive
// commands may prompt for MFA; commands whose stdin is protocol data must use
// the non-interactive path, which can still use a configured TOTP secret or
// the Web authentication cache.
func tunnelLogin(ctx context.Context, deps Deps, server config.Server, interactive bool) (jumpserver.Session, error) {
	if interactive {
		return authenticate(ctx, deps, server, newPrompter(deps))
	}
	return deps.Login(ctx, server, jumpserver.LoginOptions{AuthObserver: authLog(server.Name)})
}

// tunnelRenewState logs in again for the bound server and returns a fresh
// in-memory session state to hand to the existing owner. The owner validates
// the state and swaps it in without restarting the SSH link or losing forward
// mappings. The optional Web authentication cache may make this a cache hit.
func tunnelRenewState(
	ctx context.Context,
	deps Deps,
	configPath, serverAlias string,
	interactive bool,
) (jumpserver.SessionState, error) {
	store, err := openStore(deps, configPath)
	if err != nil {
		return jumpserver.SessionState{}, fmt.Errorf("renew tunnel session: %w", err)
	}
	server, err := resolveServer(store, serverAlias)
	if err != nil {
		return jumpserver.SessionState{}, fmt.Errorf("renew tunnel session: %w", err)
	}
	session, err := tunnelLogin(ctx, deps, server, interactive)
	if err != nil {
		return jumpserver.SessionState{}, fmt.Errorf("renew tunnel session: %w", err)
	}
	// A warm Web cache may hand back a Bearer that JumpServer already
	// rejected even though its local expiry time has not passed. Make one
	// lightweight authenticated request through the freshly created session
	// so its normal bounded recovery (including an interactive MFA prompt for
	// interactive commands) runs before the state is handed to the owner.
	if _, err := session.ListAssets(ctx, "", 1); err != nil {
		return jumpserver.SessionState{}, fmt.Errorf("renew tunnel session: verify authenticated session: %w", err)
	}
	state, err := jumpserver.ExportSession(session)
	if err != nil {
		return jumpserver.SessionState{}, fmt.Errorf("renew tunnel session: hand off credentials: %w", err)
	}
	return state, nil
}

// installTunnelRenewal gives the runtime client the callback it uses when the
// owner reports that its API session could not be renewed on its own. It is
// only called for operations that have not started yet.
func installTunnelRenewal(
	client *runtime.Client,
	deps Deps,
	configPath, serverAlias string,
	interactive bool,
) {
	client.RenewSessionState = func(ctx context.Context) (jumpserver.SessionState, error) {
		return tunnelRenewState(ctx, deps, configPath, serverAlias, interactive)
	}
}

// renewExpiredTunnelSession proactively refreshes an owner whose last API
// request failed authentication. This keeps commands that do not call the API
// themselves (forward up) from adding an unusable mapping; tunnel status and
// down never call it.
func renewExpiredTunnelSession(ctx context.Context, client *runtime.Client) error {
	status, err := client.Status(ctx)
	if err != nil || status.Auth != runtime.AuthExpired {
		return nil
	}
	if client.RenewSessionState == nil {
		return nil
	}
	state, err := client.RenewSessionState(ctx)
	if err != nil {
		return err
	}
	defer func() { state = jumpserver.SessionState{} }()
	if err := client.RenewSession(ctx, state); err != nil {
		return fmt.Errorf("renew tunnel session: %w", err)
	}
	return nil
}

// findOrStartTunnel returns a live owner without logging in when one matches
// and its session is healthy, or logs in once and starts a new owner when none
// exists. A matching owner with a different build is never taken over. If the
// owner can no longer renew its API session, the command logs in and hands the
// owner a fresh in-memory session before returning; the owner's SSH link and
// forward mappings are preserved.
func findOrStartTunnel(
	ctx context.Context,
	deps Deps,
	configPath, targetSpec string,
	start tunnelStart,
) (*runtime.Client, error) {
	target := ParseTarget(targetSpec)
	if target.Asset == "" {
		return nil, usagef("tunnel target must not be empty")
	}
	store, err := openStore(deps, configPath)
	if err != nil {
		return nil, err
	}
	meta, err := metadataServer(store, target.Server)
	if err != nil {
		return nil, err
	}
	manager := tunnelManager(deps)
	query := runtime.Query{
		Server:    serverIdentity(meta),
		AssetName: target.Asset,
		Account:   start.Account,
		Protocol:  start.Protocol,
		BuildInfo: manager.BuildInfo,
	}
	client, err := manager.Find(ctx, query)
	if err == nil {
		installTunnelRenewal(client, deps, configPath, meta.Name, start.Interactive)
		if err := renewExpiredTunnelSession(ctx, client); err != nil {
			return nil, err
		}
		return client, nil
	}
	if !errors.Is(err, runtime.ErrNotFound) {
		if errors.Is(err, runtime.ErrAmbiguous) {
			return nil, fmt.Errorf("%w; specify --account or --protocol to select one tunnel", err)
		}
		return nil, fmt.Errorf("find tunnel for %s: %w", targetSpec, err)
	}

	// No live owner: perform the normal foreground authentication. Reused
	// operations log in only when the owner cannot renew its API session
	// automatically.
	server, err := resolveServer(store, target.Server)
	if err != nil {
		return nil, err
	}
	var session jumpserver.Session
	session, err = tunnelLogin(ctx, deps, server, start.Interactive)
	if err != nil {
		return nil, fmt.Errorf("authenticate to server %q: %w", server.Name, err)
	}
	asset, err := session.ResolveAsset(ctx, target.Asset, start.Account, start.Protocol)
	if err != nil {
		if errors.Is(err, jumpserver.ErrAssetNotFound) {
			return nil, fmt.Errorf("asset %q not found on server %q: %w", target.Asset, server.Name, err)
		}
		return nil, fmt.Errorf("resolve asset %q on server %q: %w", target.Asset, server.Name, err)
	}
	if !strings.EqualFold(asset.Protocol, "ssh") {
		return nil, fmt.Errorf("asset %q resolves to protocol %q; --via tunnel requires SSH", target.Asset, asset.Protocol)
	}
	state, err := jumpserver.ExportSession(session)
	if err != nil {
		return nil, fmt.Errorf("hand off authenticated session: %w", err)
	}
	req := runtime.StartRequest{
		Target: runtime.Target{
			Server:    serverIdentity(server),
			AssetName: target.Asset,
			AssetID:   asset.ID,
			Account:   asset.Account,
			Protocol:  asset.Protocol,
		},
		SessionState: state,
		BuildInfo:    manager.BuildInfo,
		Helper:       helperConfig(start.ServeCommand, start.SFTPPath, start.Required, start.StdinWindow),
		IdleTimeout:  start.IdleTimeout,
		DisableIdle:  start.DisableIdle,
	}
	client, err = manager.Start(ctx, req)
	req.SessionState = jumpserver.SessionState{}
	if err != nil {
		if errors.Is(err, runtime.ErrAuthExpired) {
			state, renewErr := tunnelRenewState(ctx, deps, configPath, server.Name, start.Interactive)
			if renewErr == nil {
				req.SessionState = state
				client, err = manager.Start(ctx, req)
				req.SessionState = jumpserver.SessionState{}
			}
		}
		if err != nil {
			return nil, fmt.Errorf("start tunnel for %s: %w", targetSpec, err)
		}
	}
	installTunnelRenewal(client, deps, configPath, server.Name, start.Interactive)
	return client, nil
}

// newTunnelCommand builds the `tunnel` management group.
func newTunnelCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	group := &cobra.Command{
		Use:   "tunnel",
		Short: "Manage persistent, reused SSH tunnels to assets",
		Long: `Manage persistent tunnels to SSH assets through KoKo's VS Code-style
tunnel support and the compatible ` + "`jms serve`" + ` helper on the asset.

All of the participating jms executables (the local CLI, the local tunnel
process and the asset helper) must be the same build. A mismatched build is
reported and never silently reused.

An owner holds one authenticated KoKo SSH connection and its JumpServer API
session. Commands using --via tunnel borrow that SSH connection. The owner
validates the bound asset when it establishes or rebuilds the SSH/helper link.
Once that link is healthy, operations and forwarded TCP connections reuse it
as pure data-plane traffic without consulting JumpServer permissions again.
The owner renews an expired API session automatically when a link rebuild
needs authentication; otherwise the command logs in and hands the owner a
fresh session before retrying the rebuild. The default idle timeout is 30m;
active operations do not count as idle.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usagef("unknown tunnel subcommand %q", args[0])
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	group.AddCommand(
		newTunnelUpCommand(deps, rootOpts),
		newTunnelStatusCommand(deps, rootOpts),
		newTunnelDownCommand(deps, rootOpts),
	)
	return group
}

func newTunnelUpCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &tunnelOptions{}
	cmd := &cobra.Command{
		Use:   "up [flags] <asset>[@<server>]",
		Short: "Establish or reuse a persistent tunnel to an asset",
		Args:  exactlyOneTunnelTarget("tunnel up"),
		RunE: func(cmd *cobra.Command, args []string) error {
			window, err := rpc.ParseStdinWindow(opts.stdinWindow)
			if err != nil {
				return usagef("invalid --stdin-window: %v", err)
			}
			client, err := findOrStartTunnel(cmd.Context(), deps, rootOpts.configPath, args[0], tunnelStart{
				Account:      opts.account,
				Protocol:     opts.protocol,
				ServeCommand: opts.serveCommand,
				SFTPPath:     opts.sftpServer,
				StdinWindow:  window,
				Required:     rpc.Capabilities(),
				IdleTimeout:  opts.idleTimeout,
				DisableIdle:  opts.idleTimeout == 0,
				Interactive:  true,
			})
			if err != nil {
				return err
			}
			status, err := client.Status(cmd.Context())
			if err != nil {
				return fmt.Errorf("query tunnel status: %w", err)
			}
			return printTunnelStatus(deps.Stdout, status, opts.jsonOut)
		},
	}
	cmd.Flags().StringVar(&opts.account, "account", "", "account alias for target lookup")
	cmd.Flags().StringVar(&opts.protocol, "protocol", "", "asset protocol override (must resolve to ssh)")
	cmd.Flags().StringVar(&opts.serveCommand, "serve-command", defaultServeCommand,
		"asset-side jms executable used as the tunnel helper")
	cmd.Flags().StringVar(&opts.sftpServer, "sftp-server", "",
		"absolute sftp-server path on the asset (default: trusted system paths)")
	cmd.Flags().StringVar(&opts.stdinWindow, "stdin-window", "1MiB",
		"helper stdin byte-credit window (e.g. 512KiB, 4MiB; 32KiB..64MiB)")
	cmd.Flags().DurationVar(&opts.idleTimeout, "idle-timeout", runtime.DefaultIdleTimeout,
		"retire after this much idle time; 0 means never")
	cmd.Flags().BoolVar(&opts.jsonOut, "json", false, "emit status as JSON")
	return cmd
}

func newTunnelStatusCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &tunnelOptions{}
	cmd := &cobra.Command{
		Use:   "status [target]",
		Short: "Show live tunnel process, helper and protocol information",
		Long: `Show one live tunnel, or every live tunnel when no target is given.

This local query does not log in to JumpServer, create an asset session or
reset any tunnel's idle timer. Reported helper PIDs and ports belong to the
asset namespace/loopback; the port is not a local listener.

Load and latency come from owner memory: payload rates use a 5-second window
sampled every second, and recent latency covers at most 60 seconds. Open
latency includes any link rebuild and target setup. The helper probe runs every
10 seconds on an already established link and includes a fresh helper channel;
it is not a pure network RTT or application latency. The query itself triggers
no probe or network request.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				if err := rejectSelectorsWithoutTarget("tunnel status", cmd); err != nil {
					return err
				}
			}
			manager := tunnelManager(deps)
			if len(args) == 0 {
				statuses, err := manager.List(cmd.Context())
				if err != nil {
					return fmt.Errorf("list tunnels: %w", err)
				}
				if opts.jsonOut {
					views := make([]tunnelStatusView, 0, len(statuses))
					for _, status := range statuses {
						views = append(views, tunnelStatusFor(status))
					}
					return writeJSON(deps.Stdout, views)
				}
				if len(statuses) == 0 {
					_, err := fmt.Fprintln(deps.Stdout, "No active tunnels.")
					return err
				}
				for i, status := range statuses {
					if i > 0 {
						fmt.Fprintln(deps.Stdout)
					}
					if err := printTunnelStatus(deps.Stdout, status, false); err != nil {
						return err
					}
				}
				return nil
			}
			store, err := openStore(deps, rootOpts.configPath)
			if err != nil {
				return err
			}
			target := ParseTarget(args[0])
			if target.Asset == "" {
				return usagef("tunnel status target must not be empty")
			}
			meta, err := metadataServer(store, target.Server)
			if err != nil {
				return err
			}
			status, err := manager.Status(cmd.Context(), runtime.Query{
				Server: serverIdentity(meta), AssetName: target.Asset,
				Account: opts.account, Protocol: opts.protocol,
				BuildInfo: manager.BuildInfo,
			})
			if err != nil {
				return fmt.Errorf("tunnel status for %s: %w", args[0], err)
			}
			return printTunnelStatus(deps.Stdout, status, opts.jsonOut)
		},
	}
	cmd.Flags().StringVar(&opts.account, "account", "", "account alias used to choose an ambiguous tunnel (requires a target)")
	cmd.Flags().StringVar(&opts.protocol, "protocol", "", "protocol used to choose an ambiguous tunnel (requires a target)")
	cmd.Flags().BoolVar(&opts.jsonOut, "json", false, "emit status as JSON")
	return cmd
}

func newTunnelDownCommand(deps Deps, rootOpts *rootOptions) *cobra.Command {
	opts := &tunnelOptions{}
	cmd := &cobra.Command{
		Use:   "down [flags] [target]",
		Short: "Stop a Go tunnel and its active operations",
		Long: `Stop one selected Go tunnel, or every Go tunnel with --all.

Stopping does not log in to JumpServer. Active operations using the selected
owner are interrupted explicitly; they are not replayed. Python tunnel owners
are never touched. If a target matches more than one owner, specify --account.
--all stops every Go tunnel owned by this user and cannot be combined with a
target, --account, or --protocol.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.all && len(args) > 0 {
				return usagef("tunnel down accepts either a target or --all, not both")
			}
			if opts.all {
				if err := rejectSelectorsWithAll("tunnel down", cmd); err != nil {
					return err
				}
			}
			if !opts.all && len(args) == 0 {
				if err := rejectSelectorsWithoutTarget("tunnel down", cmd); err != nil {
					return err
				}
				return usagef("tunnel down requires a target or --all")
			}
			manager := tunnelManager(deps)
			if opts.all {
				statuses, err := manager.List(cmd.Context())
				if err != nil {
					return fmt.Errorf("list tunnels: %w", err)
				}
				for _, status := range statuses {
					if err := manager.Down(cmd.Context(), runtime.Query{
						Server: status.Target.Server, AssetName: status.Target.AssetName,
						Account: status.Target.Account, Protocol: status.Target.Protocol,
						BuildInfo: manager.BuildInfo,
					}); err != nil {
						return fmt.Errorf("stop tunnel for %s on %s: %w", status.Target.AssetName, status.Target.Server.Name, err)
					}
				}
				_, err = fmt.Fprintf(deps.Stdout, "Stopped %d tunnel(s).\n", len(statuses))
				return err
			}
			store, err := openStore(deps, rootOpts.configPath)
			if err != nil {
				return err
			}
			target := ParseTarget(args[0])
			if target.Asset == "" {
				return usagef("tunnel down target must not be empty")
			}
			meta, err := metadataServer(store, target.Server)
			if err != nil {
				return err
			}
			if err := manager.Down(cmd.Context(), runtime.Query{
				Server: serverIdentity(meta), AssetName: target.Asset,
				Account: opts.account, Protocol: opts.protocol,
				BuildInfo: manager.BuildInfo,
			}); err != nil {
				return fmt.Errorf("stop tunnel for %s: %w", args[0], err)
			}
			_, err = fmt.Fprintf(deps.Stdout, "Tunnel for %s stopped.\n", args[0])
			return err
		},
	}
	cmd.Flags().BoolVar(&opts.all, "all", false,
		"stop every Go tunnel owned by this user; cannot be combined with --account or --protocol")
	cmd.Flags().StringVar(&opts.account, "account", "",
		"account alias used to choose an ambiguous tunnel (requires a target; cannot be combined with --all)")
	cmd.Flags().StringVar(&opts.protocol, "protocol", "",
		"protocol used to choose an ambiguous tunnel (requires a target; cannot be combined with --all)")
	return cmd
}

func exactlyOneTunnelTarget(what string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return usagef("%s requires exactly one target <asset>[@<server>] (got %d)", what, len(args))
		}
		if ParseTarget(args[0]).Asset == "" {
			return usagef("%s target must not be empty", what)
		}
		return nil
	}
}

// tunnelStatusView is the stable JSON/human projection of runtime.Status.
// Durations are exposed as both seconds and a human-readable string; uptime is
// the daemon's monotonic uptime, not a wall-clock difference.
type tunnelStatusView struct {
	Asset            string               `json:"asset"`
	Server           string               `json:"server"`
	Account          string               `json:"account"`
	Protocol         string               `json:"protocol"`
	State            string               `json:"state"`
	Link             string               `json:"link"`
	DaemonVersion    string               `json:"daemon_version"`
	DaemonRevision   string               `json:"daemon_revision,omitempty"`
	HelperVersion    string               `json:"helper_version"`
	HelperRevision   string               `json:"helper_revision,omitempty"`
	ClientVersion    string               `json:"client_version"`
	ClientRevision   string               `json:"client_revision,omitempty"`
	ProtocolVersion  int                  `json:"protocol_version"`
	HelperProtocol   int                  `json:"helper_protocol_version"`
	Compatible       bool                 `json:"compatible"`
	PID              int                  `json:"pid"`
	Uptime           string               `json:"uptime"`
	UptimeSeconds    int64                `json:"uptime_seconds"`
	ServePID         int                  `json:"serve_pid"`
	Port             int                  `json:"port"`
	ActiveOperations int                  `json:"active_operations"`
	PTYCount         uint64               `json:"pty_count"`
	ExecCount        uint64               `json:"exec_count"`
	SFTPCount        uint64               `json:"sftp_count"`
	StdioCount       uint64               `json:"stdio_count"`
	ForwardListeners int                  `json:"forward_listeners"`
	ForwardCount     uint64               `json:"forward_count"`
	IdleTimeout      string               `json:"idle_timeout"`
	IdleDisabled     bool                 `json:"idle_disabled"`
	IdleFor          string               `json:"idle_for"`
	Capabilities     []string             `json:"capabilities"`
	Telemetry        *tunnelTelemetryView `json:"telemetry,omitempty"`
}

type tunnelTelemetryView struct {
	Load    tunnelLoadView        `json:"load"`
	Latency *runtime.LatencyStats `json:"latency,omitempty"`
	Traffic runtime.TrafficStats  `json:"traffic"`
	Probe   *runtime.ProbeStats   `json:"probe,omitempty"`
}

type tunnelLoadView struct {
	ActiveOperations int            `json:"active_operations"`
	ActiveByKind     map[string]int `json:"active_by_kind,omitempty"`
	PeakActive       int            `json:"peak_active"`
	PeakByKind       map[string]int `json:"peak_by_kind,omitempty"`
}

func tunnelStatusFor(status runtime.Status) tunnelStatusView {
	client := buildinfo.Current(buildVersion())
	state := string(status.State)
	// Old protocol-2 owners may still report the legacy auth_expired value.
	// Tunnel status only exposes tunnel state; map that legacy value so a
	// newer CLI never displays an authentication state as tunnel state.
	if status.State == runtime.StateAuthExpired {
		state = string(runtime.StateDegraded)
	}
	view := tunnelStatusView{
		Asset: status.Target.AssetName, Server: status.Target.Server.Name,
		Account: status.Target.Account, Protocol: status.Target.Protocol,
		State: state, Link: string(status.Link),
		DaemonVersion: status.Daemon.Version, DaemonRevision: status.Daemon.Revision,
		HelperVersion: status.Helper.BuildInfo.Version, HelperRevision: status.Helper.BuildInfo.Revision,
		ClientVersion: client.Version, ClientRevision: client.Revision,
		ProtocolVersion: status.ProtocolVersion, HelperProtocol: status.Helper.Protocol,
		Compatible: status.Compatible,
		PID:        status.PID, Uptime: formatUptime(status.Uptime), UptimeSeconds: int64(status.Uptime / time.Second),
		ServePID: status.Helper.ServePID, Port: status.Helper.ServePort,
		ActiveOperations: status.ActiveOps, IdleTimeout: formatDuration(status.IdleTimeout),
		IdleFor: formatDuration(status.IdleFor), Capabilities: append([]string(nil), status.Capabilities...),
		PTYCount:         status.OperationsByKind[string(runtime.OpPTY)],
		ExecCount:        status.OperationsByKind[string(runtime.OpExec)],
		SFTPCount:        status.OperationsByKind[string(runtime.OpSFTP)],
		StdioCount:       status.OperationsByKind[string(runtime.OpStdio)],
		ForwardListeners: status.ForwardListeners, ForwardCount: status.ForwardCount,
	}
	view.IdleDisabled = status.IdleDisabled
	if status.IdleDisabled {
		view.IdleTimeout = "never"
	}
	if view.Capabilities == nil {
		view.Capabilities = []string{}
	}
	if status.Telemetry != nil {
		load := tunnelLoadView{
			ActiveOperations: status.ActiveOps,
			PeakActive:       status.Telemetry.Load.PeakActive,
		}
		if len(status.ActiveByKind) > 0 {
			load.ActiveByKind = make(map[string]int, len(status.ActiveByKind))
			for kind, active := range status.ActiveByKind {
				load.ActiveByKind[kind] = active
			}
		}
		if len(status.Telemetry.Load.PeakByKind) > 0 {
			load.PeakByKind = make(map[string]int, len(status.Telemetry.Load.PeakByKind))
			for kind, peak := range status.Telemetry.Load.PeakByKind {
				load.PeakByKind[kind] = peak
			}
		}
		view.Telemetry = &tunnelTelemetryView{
			Load:    load,
			Latency: status.Telemetry.Latency,
			Traffic: status.Telemetry.Traffic,
			Probe:   status.Telemetry.Probe,
		}
	}
	return view
}

func printTunnelStatus(w io.Writer, status runtime.Status, jsonOut bool) error {
	view := tunnelStatusFor(status)
	if jsonOut {
		return writeJSON(w, view)
	}
	target := view.Asset
	if view.Server != "" {
		target += "@" + view.Server
	}
	fmt.Fprintf(w, "%s account=%s protocol=%s state=%s\n", target, displayEmpty(view.Account), displayEmpty(view.Protocol), view.State)
	fmt.Fprintf(w, "daemon: version=%s revision=%s pid=%d uptime=%s protocol=%d\n",
		displayEmpty(view.DaemonVersion), displayEmpty(view.DaemonRevision), view.PID, view.Uptime, view.ProtocolVersion)
	fmt.Fprintf(w, "helper: version=%s revision=%s pid=%d port=%d protocol=%d link=%s\n",
		displayEmpty(view.HelperVersion), displayEmpty(view.HelperRevision), view.ServePID, view.Port, view.HelperProtocol, view.Link)
	fmt.Fprintf(w, "client: version=%s revision=%s compatible=%t\n",
		displayEmpty(view.ClientVersion), displayEmpty(view.ClientRevision), view.Compatible)
	fmt.Fprintf(w, "active=%d idle=%s idle_timeout=%s capabilities=%s\n",
		view.ActiveOperations, view.IdleFor, view.IdleTimeout, strings.Join(view.Capabilities, ","))
	fmt.Fprintf(w, "operations: pty(logins)=%d exec=%d sftp=%d stdio=%d\n",
		view.PTYCount, view.ExecCount, view.SFTPCount, view.StdioCount)
	fmt.Fprintf(w, "forwarding: listeners=%d total=%d\n", view.ForwardListeners, view.ForwardCount)
	if view.Telemetry == nil {
		fmt.Fprintln(w, "telemetry: unavailable (owner does not report load/latency)")
		return nil
	}
	load := view.Telemetry.Load
	if _, err := fmt.Fprintf(w, "load: active_by_kind=%s peak=%d peak_by_kind=%s\n",
		formatKindCounts(load.ActiveByKind), load.PeakActive, formatKindCounts(load.PeakByKind)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "traffic: out(local->asset)=%s in(asset->local)=%s (window=%s age=%s) total_out=%s total_in=%s\n",
		formatByteRate(view.Telemetry.Traffic.OutBytesPerSecond),
		formatByteRate(view.Telemetry.Traffic.InBytesPerSecond),
		formatSeconds(view.Telemetry.Traffic.RateWindowSeconds),
		formatSeconds(view.Telemetry.Traffic.SampleAgeSeconds),
		formatByteCount(view.Telemetry.Traffic.OutBytesTotal),
		formatByteCount(view.Telemetry.Traffic.InBytesTotal)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "latency: %s; %s\n",
		formatLatency("open", latencyOpen(view.Telemetry.Latency)),
		formatLatency("link_setup", latencyLink(view.Telemetry.Latency))); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "probe: %s\n", formatProbe(view.Telemetry.Probe))
	return err
}

func latencyOpen(latency *runtime.LatencyStats) *runtime.LatencySummary {
	if latency == nil {
		return nil
	}
	return latency.Open
}

func latencyLink(latency *runtime.LatencyStats) *runtime.LatencySummary {
	if latency == nil {
		return nil
	}
	return latency.LinkSetup
}

func formatKindCounts(counts map[string]int) string {
	if len(counts) == 0 {
		return "-"
	}
	kinds := make([]string, 0, len(counts))
	for kind := range counts {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	parts := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		parts = append(parts, fmt.Sprintf("%s=%d", kind, counts[kind]))
	}
	return strings.Join(parts, ",")
}

func formatLatency(label string, summary *runtime.LatencySummary) string {
	if summary == nil {
		return label + "=n/a (no recent samples)"
	}
	return fmt.Sprintf("%s p50=%s p95=%s max=%s last=%s n=%d", label,
		formatMillis(summary.P50MS), formatMillis(summary.P95MS), formatMillis(summary.MaxMS),
		formatMillis(summary.LastMS), summary.Samples)
}

func formatProbe(probe *runtime.ProbeStats) string {
	if probe == nil {
		return "not attempted"
	}
	if probe.LastAttemptFailed {
		detail := fmt.Sprintf("failed (last attempt %s ago", formatSeconds(probe.LastAttemptAgeSeconds))
		if probe.ConsecutiveFailures > 0 {
			detail += fmt.Sprintf(", %d consecutive", probe.ConsecutiveFailures)
		}
		if probe.LastSuccessAgeSeconds != nil {
			detail += fmt.Sprintf("; last success %s ago", formatSeconds(*probe.LastSuccessAgeSeconds))
		}
		detail += ")"
		if probe.Recent != nil {
			detail += fmt.Sprintf("; recent successes p50=%s p95=%s n=%d",
				formatMillis(probe.Recent.P50MS), formatMillis(probe.Recent.P95MS), probe.Recent.Samples)
		}
		return detail
	}
	if probe.Recent == nil {
		detail := "unavailable (no recent successful probe"
		if probe.LastSuccessAgeSeconds != nil {
			detail += fmt.Sprintf("; last success %s ago", formatSeconds(*probe.LastSuccessAgeSeconds))
		}
		return detail + ")"
	}
	age := ""
	if probe.LastSuccessAgeSeconds != nil {
		age = fmt.Sprintf(" age=%s", formatSeconds(*probe.LastSuccessAgeSeconds))
	}
	return fmt.Sprintf("helper_roundtrip last=%s p50=%s p95=%s max=%s n=%d%s",
		formatMillis(probe.Recent.LastMS), formatMillis(probe.Recent.P50MS),
		formatMillis(probe.Recent.P95MS), formatMillis(probe.Recent.MaxMS),
		probe.Recent.Samples, age)
}

func formatMillis(value float64) string {
	if value >= 1000 {
		return fmt.Sprintf("%.2fs", value/1000)
	}
	return fmt.Sprintf("%.2fms", value)
}

func formatSeconds(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64) + "s"
}

func formatByteRate(value float64) string {
	return formatByteValue(value) + "/s"
}

func formatByteCount(value uint64) string {
	return formatByteValue(float64(value))
}

func formatByteValue(value float64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	unit := 0
	for value >= 1024 && unit < len(units)-1 {
		value /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%.0f%s", value, units[unit])
	}
	return fmt.Sprintf("%.1f%s", value, units[unit])
}

func displayEmpty(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

// formatUptime renders a duration with days, hours, minutes and seconds,
// omitting leading zero units while retaining seconds.
func formatUptime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int64(d / time.Second)
	days := total / 86400
	total %= 86400
	hours := total / 3600
	total %= 3600
	minutes := total / 60
	seconds := total % 60
	var parts []string
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%dd", days))
	}
	if hours > 0 || days > 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if minutes > 0 || hours > 0 || days > 0 {
		parts = append(parts, fmt.Sprintf("%dm", minutes))
	}
	parts = append(parts, fmt.Sprintf("%ds", seconds))
	return strings.Join(parts, " ")
}

func formatDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d%time.Minute == 0 {
		hours := int64(d / time.Hour)
		minutes := int64((d % time.Hour) / time.Minute)
		switch {
		case hours > 0 && minutes == 0:
			return fmt.Sprintf("%dh", hours)
		case hours > 0:
			return fmt.Sprintf("%dh %dm", hours, minutes)
		default:
			return fmt.Sprintf("%dm", minutes)
		}
	}
	return formatUptime(d)
}

func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}
