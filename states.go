package main

// stateLabel 是连接状态的中文名称，界面与 CLI（status/apps list）共用。
func stateLabel(state string) string {
	switch state {
	case relayStateConnected:
		return "已连接"
	case relayStateConnecting:
		return "连接中"
	case relayStateReconnecting:
		return "重连中"
	case relayStateFailed:
		return "已终止"
	case relayStateDisconnected:
		return "已断开"
	default:
		return "已停止"
	}
}
