package mcp

// The schemas below mirror the Python reference tool signatures:
//
//   - required parameters are listed in "required" and have a plain "string"
//     (or "integer") type;
//   - optional string parameters are nullable with default null, matching the
//     Python `str | None = None` annotations;
//   - jms_exec's optional timeout is an integer defaulting to 30.
//
// Additional properties are intentionally not rejected, matching the Python
// server: unknown arguments are ignored. The SDK validates every call against
// these schemas before invoking the handler, and also applies the defaults.

const configPathProperty = `{"type": ["string", "null"], "default": null, "description": "Path to config.yaml; overrides the server default."}`
const serverProperty = `{"type": ["string", "null"], "default": null, "description": "Server alias; omitted or empty uses the default server."}`

const schemaConfigList = `{
  "type": "object",
  "properties": {
    "config_path": ` + configPathProperty + `
  }
}`

const schemaLS = `{
  "type": "object",
  "properties": {
    "server": ` + serverProperty + `,
    "keyword": {"type": ["string", "null"], "default": null, "description": "Search keyword; when non-empty, searches all pages and ignores the default limit."},
    "config_path": ` + configPathProperty + `
  }
}`

const schemaResolveAsset = `{
  "type": "object",
  "properties": {
    "asset": {"type": "string", "description": "Asset name to look up."},
    "server": ` + serverProperty + `,
    "config_path": ` + configPathProperty + `
  },
  "required": ["asset"]
}`

const schemaExec = `{
  "type": "object",
  "properties": {
    "asset": {"type": "string", "description": "Asset name to run the command on."},
    "command": {"type": "string", "description": "Remote command to execute."},
    "server": ` + serverProperty + `,
    "config_path": ` + configPathProperty + `,
    "timeout": {"type": "integer", "default": 30, "description": "Overall command timeout in seconds (default 30; must be positive)."}
  },
  "required": ["asset", "command"]
}`

const schemaSFTPUpload = `{
  "type": "object",
  "properties": {
    "src": {"type": "string", "description": "Local source file or directory path."},
    "asset": {"type": "string", "description": "Target asset name."},
    "dst": {"type": "string", "description": "Remote destination path."},
    "server": ` + serverProperty + `,
    "config_path": ` + configPathProperty + `
  },
  "required": ["src", "asset", "dst"]
}`

const schemaSFTPDownload = `{
  "type": "object",
  "properties": {
    "asset": {"type": "string", "description": "Source asset name."},
    "src": {"type": "string", "description": "Remote source path."},
    "dst": {"type": "string", "description": "Local destination path."},
    "server": ` + serverProperty + `,
    "config_path": ` + configPathProperty + `
  },
  "required": ["asset", "src", "dst"]
}`

const schemaSFTPRelay = `{
  "type": "object",
  "properties": {
    "src_spec": {"type": "string", "description": "Source remote spec <asset>[@server]:<path>."},
    "dst_spec": {"type": "string", "description": "Destination remote spec <asset>[@server]:<path>."},
    "config_path": ` + configPathProperty + `
  },
  "required": ["src_spec", "dst_spec"]
}`

// configListInput is the argument object of jms_config_list.
type configListInput struct {
	ConfigPath *string `json:"config_path,omitempty"`
}

// lsInput is the argument object of jms_ls.
type lsInput struct {
	Server     *string `json:"server,omitempty"`
	Keyword    *string `json:"keyword,omitempty"`
	ConfigPath *string `json:"config_path,omitempty"`
}

// resolveAssetInput is the argument object of jms_resolve_asset.
type resolveAssetInput struct {
	Asset      string  `json:"asset"`
	Server     *string `json:"server,omitempty"`
	ConfigPath *string `json:"config_path,omitempty"`
}

// execInput is the argument object of jms_exec.
type execInput struct {
	Asset      string  `json:"asset"`
	Command    string  `json:"command"`
	Server     *string `json:"server,omitempty"`
	ConfigPath *string `json:"config_path,omitempty"`
	Timeout    *int    `json:"timeout,omitempty"`
}

// sftpUploadInput is the argument object of jms_sftp_upload.
type sftpUploadInput struct {
	Src        string  `json:"src"`
	Asset      string  `json:"asset"`
	Dst        string  `json:"dst"`
	Server     *string `json:"server,omitempty"`
	ConfigPath *string `json:"config_path,omitempty"`
}

// sftpDownloadInput is the argument object of jms_sftp_download.
type sftpDownloadInput struct {
	Asset      string  `json:"asset"`
	Src        string  `json:"src"`
	Dst        string  `json:"dst"`
	Server     *string `json:"server,omitempty"`
	ConfigPath *string `json:"config_path,omitempty"`
}

// sftpRelayInput is the argument object of jms_sftp_relay.
type sftpRelayInput struct {
	SrcSpec    string  `json:"src_spec"`
	DstSpec    string  `json:"dst_spec"`
	ConfigPath *string `json:"config_path,omitempty"`
}
