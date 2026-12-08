package main

// `ygg caddy-routes`: the Caddy routes that serve each part beside the
// dashboard, /ygg/<part>/* to the part, for a site block to import. Written
// from Yggdrasil's own list of parts, at YGG_<PART>_URL, so a new part is
// served once install.sh writes the file again (/etc/caddy/ygg-parts.caddy).

import (
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"

	"yggdrasil/internal/where"
)

// caddyRoutes writes a route for every part, by name.
func caddyRoutes(w io.Writer) error {
	names := make([]string, 0, len(where.Ports))
	for name := range where.Ports {
		names = append(names, name)
	}
	sort.Strings(names)
	fmt.Fprintln(w, "# Written by `ygg caddy-routes` on each install and ygg upgrade: edits are lost.")
	fmt.Fprintln(w, "# Each part beside the dashboard, flushed at once for streamed answers.")
	for _, name := range names {
		target := where.URL(name)
		u, err := url.Parse(target)
		if err != nil || u.Host == "" || strings.Trim(u.Path, "/") != "" {
			fmt.Fprintf(w, "# %s: YGG_%s_URL (%s) is not a plain address, so it has no route\n", name, strings.ToUpper(name), target)
			continue
		}
		upstream := u.Host
		if u.Scheme == "https" {
			upstream = "https://" + u.Host
		}
		fmt.Fprintf(w, "handle_path /ygg/%s/* {\n\treverse_proxy %s {\n\t\tflush_interval -1\n\t}\n}\n", name, upstream)
	}
	return nil
}

func caddyRoutesCommand(args []string) int {
	if len(args) > 0 {
		fmt.Fprintln(out, "usage: ygg caddy-routes")
		return 2
	}
	if err := caddyRoutes(out); err != nil {
		return failed("caddy-routes", err)
	}
	return 0
}
