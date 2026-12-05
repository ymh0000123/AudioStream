//go:build windows && smtcembed

package webplayer

import _ "embed"

//go:embed smtc_embed.dll
var embeddedSmtcDLL []byte

func init() { smtcDLLData = embeddedSmtcDLL }
