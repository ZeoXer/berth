package titleprefix

import _ "embed"

// Source is the plugin file berth copies into the proxy container. It is
// kept apart from this file so the copy has no go:embed for Yaegi to handle.
//
//go:embed titleprefix.go
var Source string

// ModuleName is the module path Traefik loads the plugin by. Yaegi needs its
// last element to match the package name.
const ModuleName = "github.com/berth/titleprefix"
