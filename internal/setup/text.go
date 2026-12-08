package setup

import "github.com/samuelncui/djisimbox/internal/config"

// texts holds every user-facing string for one language.
type texts struct {
	badConfig           string
	startNew            string
	askAPIID            string
	askAPIHash          string
	badAPI              string
	tooManyAPI          string
	needLogin           string
	askPhone            string
	askCode             string
	codeSentApp         string
	codeSentSMS         string
	codeSentOther       string
	askPassword         string
	loginRejected       string
	accountReady        string
	noSIM               string
	noSIMQuit           string
	simsFound           string
	numberUnknown       string
	simLabel            string
	chatsHeader         string
	chatsEmpty          string
	chatsFailed         string
	currentRecips       string
	hintKeep            string
	hintSkip            string
	badRecipients       string
	keptRoutes          string
	summaryTitle        string
	summaryLanguage     string
	summaryAccount      string
	notForwarded        string
	askSave             string
	noChanges           string
	saved               string
	serviceStarted      string
	serviceNotInstalled string
	serviceNotChanged   string
	cannotReach         string
	retryPrompt         string
	waitingSIM          string
	restartFailed       string
	askAgain            string
	unconfigured        string
	configHeader        string
}

var texts_en = texts{
	badConfig:           "The existing configuration cannot be used: %v",
	startNew:            "Start a new configuration instead? The saved Telegram API settings are kept. [y/N]",
	askAPIID:            "api_id of the gateway account's API application (https://my.telegram.org, API development tools):",
	askAPIHash:          "api_hash (typing is hidden):",
	badAPI:              "The api_id must be a number and the api_hash 32 hexadecimal characters. Try again.",
	tooManyAPI:          "no valid api_id and api_hash after 3 attempts",
	needLogin:           "Sign in the gateway account. Use a dedicated Telegram account: notifications and calls come from it.",
	askPhone:            "Phone number with country code, such as +6581234567:",
	askCode:             "Login code (%s):",
	codeSentApp:         "sent to the Telegram app where this account is signed in",
	codeSentSMS:         "sent by SMS",
	codeSentOther:       "sent by Telegram",
	askPassword:         "Two-step verification password (typing is hidden):",
	loginRejected:       "Telegram did not accept the login (%v). Try again.",
	accountReady:        "Telegram account: %s",
	noSIM:               "No SIM found. Connect the modem with its SIM, then press Enter to retry (q to quit):",
	noSIMQuit:           "no SIM found",
	simsFound:           "SIM cards found:",
	numberUnknown:       "number unknown",
	simLabel:            "%s (ICCID ending %s)",
	chatsHeader:         "Contacts of the account:",
	chatsEmpty:          "The account has no contacts yet. Add each recipient as a contact in Telegram, then press Enter to refresh, or type a user ID.",
	chatsFailed:         "Contacts cannot be listed. Type user IDs instead.",
	currentRecips:       "Current recipients: %s",
	hintKeep:            "Recipients: list numbers or user IDs, separated by commas or spaces. Enter keeps the current ones, - stops forwarding.",
	hintSkip:            "Recipients: list numbers or user IDs, separated by commas or spaces. Enter skips this SIM, - does the same.",
	badRecipients:       "Not understood: %q. Use a number from the list, or a user ID (4 or more digits).",
	keptRoutes:          "%d configured SIM(s) not connected now were kept unchanged.",
	summaryTitle:        "Summary:",
	summaryLanguage:     "Language: %s",
	summaryAccount:      "Telegram account: %s",
	notForwarded:        "not forwarded",
	askSave:             "Save? [Y/n]",
	noChanges:           "No changes saved",
	saved:               "Saved %s and %s.",
	serviceStarted:      "The djisimbox service is enabled and running with the new settings.",
	restartFailed:       "Settings saved, but the service could not be started",
	serviceNotInstalled: "The djisimbox service is not installed yet; it will use these settings once installed.",
	serviceNotChanged:   "%s is not the service's configuration file, so the service was not changed.",
	cannotReach:         "Cannot reach Telegram. Check the network connection.",
	retryPrompt:         "Try again? [Y/n]",
	waitingSIM:          "Waiting for the SIM (up to 60 seconds)...",
	askAgain:            "Please answer y or n.",
	unconfigured:        "%s has no recipients yet; set them with --route or run the guide interactively.",
	configHeader: `# DJI SIM Box configuration, written by "sudo djisimbox setup".
# Run the guide again to change it, or edit by hand and restart: sudo systemctl restart djisimbox
# To label a SIM in notifications, add 'name: Work phone' under its iccid; otherwise its phone number is shown.
`,
}

var texts_zh = texts{
	badConfig:           "现有配置无法使用：%v",
	startNew:            "是否改为新建配置？已保存的 Telegram API 设置会保留。[y/N]",
	askAPIID:            "网关账号 API 应用的 api_id（在 https://my.telegram.org 的 API development tools 获取）：",
	askAPIHash:          "api_hash（输入不会显示）：",
	badAPI:              "api_id 应为数字，api_hash 应为 32 位十六进制字符，请重试。",
	tooManyAPI:          "3 次尝试后仍无有效的 api_id 和 api_hash",
	needLogin:           "请登录网关账号。建议使用专门的 Telegram 账号：通知和电话都由它发出。",
	askPhone:            "手机号（带国家码，例如 +6581234567）：",
	askCode:             "验证码（%s）：",
	codeSentApp:         "已发到该账号已登录的 Telegram App",
	codeSentSMS:         "已通过短信发送",
	codeSentOther:       "已由 Telegram 发送",
	askPassword:         "两步验证密码（输入不会显示）：",
	loginRejected:       "Telegram 未接受此次登录（%v），请重试。",
	accountReady:        "Telegram 账号：%s",
	noSIM:               "未发现 SIM 卡。请连接带 SIM 卡的调制解调器后按回车重试（输入 q 退出）：",
	noSIMQuit:           "未发现 SIM 卡",
	simsFound:           "发现的 SIM 卡：",
	numberUnknown:       "号码未知",
	simLabel:            "%s（ICCID 尾号 %s）",
	chatsHeader:         "该账号的联系人：",
	chatsEmpty:          "该账号还没有联系人。请在 Telegram 里把每位接收人加为联系人，然后按回车刷新，或直接输入用户 ID。",
	chatsFailed:         "无法列出联系人，请直接输入用户 ID。",
	currentRecips:       "当前接收人：%s",
	hintKeep:            "接收人：输入列表序号或用户 ID，用逗号或空格分隔。回车保持不变，- 停止转发。",
	hintSkip:            "接收人：输入列表序号或用户 ID，用逗号或空格分隔。回车跳过此 SIM 卡，- 效果相同。",
	badRecipients:       "无法识别：%q。请输入列表中的序号，或用户 ID（至少 4 位数字）。",
	keptRoutes:          "另有 %d 张已配置但当前未连接的 SIM 卡，配置保持不变。",
	summaryTitle:        "配置摘要：",
	summaryLanguage:     "语言：%s",
	summaryAccount:      "Telegram 账号：%s",
	notForwarded:        "不转发",
	askSave:             "保存？[Y/n]",
	noChanges:           "未保存任何更改",
	saved:               "已保存 %s 和 %s。",
	serviceStarted:      "djisimbox 服务已启用并使用新设置运行。",
	restartFailed:       "设置已保存，但服务启动失败",
	serviceNotInstalled: "djisimbox 服务尚未安装；安装后将使用这些设置。",
	serviceNotChanged:   "%s 不是服务使用的配置文件，因此未改动服务。",
	cannotReach:         "无法连接 Telegram，请检查网络。",
	retryPrompt:         "是否重试？[Y/n]",
	waitingSIM:          "正在等待 SIM 卡（最多 60 秒）……",
	askAgain:            "请回答 y 或 n。",
	unconfigured:        "%s 尚未设置接收人；请使用 --route 设置，或交互运行该向导。",
	configHeader: `# DJI SIM Box 配置，由 "sudo djisimbox setup" 生成。
# 可再次运行该向导修改，或手工编辑后重启：sudo systemctl restart djisimbox
# 如需在通知中给 SIM 卡加标签，在其 iccid 下添加 'name: 工作手机'；否则显示 SIM 卡的手机号码。
`,
}

func textsFor(language string) *texts {
	if language == config.LanguageEnglish {
		return &texts_en
	}
	return &texts_zh
}
