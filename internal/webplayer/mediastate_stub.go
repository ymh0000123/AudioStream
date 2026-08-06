//go:build !windows

package webplayer

func querySmtcViaDLL() *smtcState {
	return nil
}

// CloseSmtcDLL 非 Windows 平台的空实现。
func CloseSmtcDLL() {}
