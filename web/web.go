// Package web embeds the static front-end.
package web

import "embed"

//go:embed static
var Static embed.FS
