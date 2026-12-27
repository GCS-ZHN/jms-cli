package cli

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// printConfigList writes the metadata table for `config list`, matching the
// Python CLI's Alias/Host/Username/Default columns with a "*" marker on the
// default server. It receives metadata only, so it can never print secrets.
func printConfigList(w io.Writer, cfg *config.Config) {
	aliases := make([]string, 0, len(cfg.Servers))
	for alias := range cfg.Servers {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)

	fmt.Fprintf(w, "%-20s%-36s%-20s%s\n", "Alias", "Host", "Username", "Default")
	fmt.Fprintln(w, strings.Repeat("-", 78))
	for _, alias := range aliases {
		srv := cfg.Servers[alias]
		marker := ""
		if alias == cfg.Default {
			marker = "*"
		}
		fmt.Fprintf(w, "%-20s%-36s%-20s%s\n", alias, srv.Host, srv.Username, marker)
	}
	fmt.Fprintf(w, "\nTotal: %d server(s)\n", len(aliases))
}

// printAssets writes the asset table used by `ls`. Column widths follow the
// Python CLI: Name 35, Address 20, Platform 15, Type 10.
func printAssets(w io.Writer, assets []jumpserver.Asset) {
	if len(assets) == 0 {
		fmt.Fprintln(w, "No assets found.")
		return
	}
	fmt.Fprintf(w, "\n%-35s %-20s %-15s %-10s\n", "Name", "Address", "Platform", "Type")
	fmt.Fprintln(w, strings.Repeat("-", 80))
	for _, a := range assets {
		fmt.Fprintf(w, "%-35s %-20s %-15s %-10s\n",
			singleLine(a.Name), singleLine(a.Address), singleLine(a.Platform), singleLine(a.Type))
	}
	fmt.Fprintf(w, "\nTotal: %d asset(s)\n", len(assets))
}

// singleLine flattens control characters so server-provided values cannot
// break the table layout.
func singleLine(value string) string {
	replacer := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
	return replacer.Replace(value)
}
