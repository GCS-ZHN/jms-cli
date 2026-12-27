package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// configList implements jms_config_list. It lists configured server metadata
// only: Store.Load never resolves credentials, decrypts AES ciphertext or
// touches the OS keyring, and no login is performed.
func (t *toolset) configList(_ context.Context, _ *sdk.CallToolRequest, in configListInput) (*sdk.CallToolResult, any, error) {
	scrub := newSecretScrubber()
	store, err := t.openStore(t.configPath(in.ConfigPath))
	if err != nil {
		return t.fail(scrub, err)
	}
	cfg, err := store.Load()
	if err != nil {
		return t.fail(scrub, err)
	}
	return textResult(formatConfigList(cfg)), nil, nil
}
