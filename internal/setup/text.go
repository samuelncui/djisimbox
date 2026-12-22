package setup

import "github.com/samuelncui/djisimbox/internal/config"

// texts holds every user-facing string for one language.
type texts struct {
	badConfig           string
	startNew            string
	askToken            string
	badToken            string
	tokenRejected       string
	tooManyTokens       string
	botReady            string
	savedRejected       string
	askSignIn           string
	keptSignedOut       string
	signedOut           string
	emptyModem          string
	modemModel          string
	factoryModems       string
	askCalls            string
	askNumber           string
	badNumber           string
	servicePaused       string
	summaryBot          string
	callsOff            string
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
	startNew:            "Start a new configuration instead? The saved bot token and Telegram API settings are kept. [y/N]",
	askToken:            "Paste the bot token from @BotFather (typing is hidden). The bot sends notifications and takes commands:",
	badToken:            "That does not look like a bot token. Try again.",
	tokenRejected:       "Telegram did not accept that token (%v). Try again.",
	tooManyTokens:       "no valid bot token after 3 attempts",
	botReady:            "Bot verified: @%s",
	savedRejected:       "Telegram did not accept the saved bot token (%v).",
	askSignIn:           "The phone-call account is signed out or restricted. Sign in again? n turns phone calls off. [Y/n]",
	keptSignedOut:       "The phone-call account is signed out or restricted. Its settings are kept, and there are no calls until you run sudo djisimbox setup and sign in.",
	signedOut:           "signed out; no calls until signed in again",
	emptyModem:          "No SIM card read from modem %s.",
	modemModel:          "%s (%s)",
	factoryModems:       "%d DJI modem(s) connected still in the factory state. Each must be converted once before it can be used: https://github.com/samuelncui/djisimbox/blob/main/modem/unlock.md (the page is in Chinese).",
	askCalls:            "Set up phone calls too? They need a separate Telegram account that places the calls. [y/N]",
	askNumber:           "%s does not report its phone number. Type the SIM's number to name it by number in notifications (Enter skips):",
	badNumber:           "A phone number is digits, optionally after a leading +, such as +6581234567. Try again.",
	servicePaused:       "The service is stopped while the guide reads the bot's chats; it starts again at the end.",
	summaryBot:          "Bot: @%s",
	callsOff:            "not set up",
	askAPIID:            "api_id of the gateway account's API application (https://my.telegram.org, API development tools):",
	askAPIHash:          "api_hash (typing is hidden):",
	badAPI:              "The api_id must be a number and the api_hash 32 hexadecimal characters. Try again.",
	tooManyAPI:          "no valid api_id and api_hash after 3 attempts",
	needLogin:           "Sign in the phone-call account. Use a dedicated Telegram account: the calls come from it.",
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
	chatsHeader:         "People who recently wrote to the bot:",
	chatsEmpty:          "Nobody listed yet. Ask each recipient to send the bot any message now, then type r to refresh the list, or type a user ID.",
	chatsFailed:         "Chats cannot be listed (a webhook or another program may be using the bot). Type user IDs instead, or r to try again.",
	currentRecips:       "Current recipients: %s",
	hintKeep:            "Recipients: list numbers or user IDs, separated by commas or spaces. Enter keeps the current ones, - stops forwarding. Someone missing? Have them send the bot a message now, then type r to refresh the list.",
	hintSkip:            "Recipients: list numbers or user IDs, separated by commas or spaces. Enter skips this SIM, - does the same. Someone missing? Have them send the bot a message now, then type r to refresh the list.",
	badRecipients:       "Not understood: %q. Use a number from the list, or a user ID (4 or more digits).",
	keptRoutes:          "%d configured SIM(s) not connected now were kept unchanged.",
	summaryTitle:        "Summary:",
	summaryLanguage:     "Language: %s",
	summaryAccount:      "Phone calls: %s",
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
	waitingSIM:          "Waiting for the modems and SIM cards (up to 60 seconds)...",
	askAgain:            "Please answer y or n.",
	unconfigured:        "%s has no recipients yet; set them with --route or run the guide interactively.",
	configHeader: `# DJI SIM Box configuration, written by "sudo djisimbox setup".
# Run the guide again to change it, or edit by hand and restart: sudo systemctl restart djisimbox
# Notifications name a SIM by its phone number, or by 'name: Work phone' added under its iccid.
# For a SIM that does not report its number, add 'number: "+6581234567"' under its iccid.
`,
}

var texts_zh = texts{
	badConfig:           "现有配置无法使用：%v",
	startNew:            "是否改为新建配置？已保存的机器人令牌和 Telegram API 设置会保留。[y/N]",
	askToken:            "请粘贴 @BotFather 给出的机器人令牌（输入不会显示）。机器人负责发通知、收命令：",
	badToken:            "这不像机器人令牌，请重试。",
	tokenRejected:       "Telegram 未接受该令牌（%v），请重试。",
	tooManyTokens:       "3 次尝试后仍无有效的机器人令牌",
	botReady:            "机器人已验证：@%s",
	savedRejected:       "Telegram 未接受已保存的机器人令牌（%v）。",
	askSignIn:           "打电话账号已登出或受限。要重新登录吗？选 n 会关闭打电话功能。[Y/n]",
	keptSignedOut:       "打电话账号已登出或受限。设置保留不变；运行 sudo djisimbox setup 重新登录之前不能打电话。",
	signedOut:           "已登出；重新登录前不能打电话",
	emptyModem:          "没有读到 SIM 卡的调制解调器：%s。",
	modemModel:          "%s（%s）",
	factoryModems:       "连接着 %d 个出厂状态的 DJI 模块。每个都要先转换一次才能使用：https://github.com/samuelncui/djisimbox/blob/main/modem/unlock.md",
	askCalls:            "要同时设置打电话功能吗？需要另一个专门用来打电话的 Telegram 账号。[y/N]",
	askNumber:           "%s 读不到本机号码。输入这张卡的电话号码，提醒里就用号码标记它（直接回车跳过）：",
	badNumber:           "号码应为数字，可以带开头的 +，例如 +6581234567，请重试。",
	servicePaused:       "读取机器人的聊天期间已暂停服务，向导结束时会重新启动。",
	summaryBot:          "机器人：@%s",
	callsOff:            "未设置",
	askAPIID:            "网关账号 API 应用的 api_id（在 https://my.telegram.org 的 API development tools 获取）：",
	askAPIHash:          "api_hash（输入不会显示）：",
	badAPI:              "api_id 应为数字，api_hash 应为 32 位十六进制字符，请重试。",
	tooManyAPI:          "3 次尝试后仍无有效的 api_id 和 api_hash",
	needLogin:           "请登录打电话用的账号。建议使用专门的 Telegram 账号：电话都由它打出。",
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
	chatsHeader:         "最近给机器人发过消息的人：",
	chatsEmpty:          "列表里还没有人。请让每位接收人现在给机器人发任意一条消息，然后输入 r 刷新列表，或直接输入用户 ID。",
	chatsFailed:         "无法列出聊天（可能有 webhook 或其他程序正在使用该机器人），请直接输入用户 ID，或输入 r 重试。",
	currentRecips:       "当前接收人：%s",
	hintKeep:            "接收人：输入列表序号或用户 ID，用逗号或空格分隔。回车保持不变，- 停止转发。列表里缺人时，请对方现在给机器人发一条消息，然后输入 r 刷新列表。",
	hintSkip:            "接收人：输入列表序号或用户 ID，用逗号或空格分隔。回车跳过此 SIM 卡，- 效果相同。列表里缺人时，请对方现在给机器人发一条消息，然后输入 r 刷新列表。",
	badRecipients:       "无法识别：%q。请输入列表中的序号，或用户 ID（至少 4 位数字）。",
	keptRoutes:          "另有 %d 张已配置但当前未连接的 SIM 卡，配置保持不变。",
	summaryTitle:        "配置摘要：",
	summaryLanguage:     "语言：%s",
	summaryAccount:      "打电话：%s",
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
	waitingSIM:          "正在等待调制解调器和 SIM 卡（最多 60 秒）……",
	askAgain:            "请回答 y 或 n。",
	unconfigured:        "%s 尚未设置接收人；请使用 --route 设置，或交互运行该向导。",
	configHeader: `# DJI SIM Box 配置，由 "sudo djisimbox setup" 生成。
# 可再次运行该向导修改，或手工编辑后重启：sudo systemctl restart djisimbox
# 通知里用电话号码标记 SIM 卡；也可以在其 iccid 下添加 'name: 工作手机' 自定标签。
# SIM 卡读不到本机号码时，在其 iccid 下添加 'number: "+6581234567"'。
`,
}

func textsFor(language string) *texts {
	if language == config.LanguageEnglish {
		return &texts_en
	}
	return &texts_zh
}
