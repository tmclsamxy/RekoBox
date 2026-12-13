package main

// 访问目标的可读化：把域名归一化，并尽量翻成中文/品牌名给控制台展示。
//
// 只做「后缀匹配」：www.baidu.com → baidu.com → 百度；无法识别的保留原始域名或 IP。
// 匹配从最长后缀开始逐级退，所以 pan.baidu.com 会优先命中它自己的条目。
//
// 这张表只影响展示，不影响存储：落盘的永远是客户端上报的原始域名/IP。

import (
	"strings"
)

// hostLabels 是「后缀 → 展示名」。键一律小写、不带 www、不带端口。
var hostLabels = map[string]string{
	// ---- 国内 ----
	"baidu.com":           "百度",
	"bdstatic.com":        "百度静态资源",
	"pan.baidu.com":       "百度网盘",
	"tieba.baidu.com":     "百度贴吧",
	"map.baidu.com":       "百度地图",
	"baidupcs.com":        "百度网盘",
	"qq.com":              "腾讯",
	"weixin.qq.com":       "微信",
	"wx.qq.com":           "微信",
	"mp.weixin.qq.com":    "微信公众号",
	"mail.qq.com":         "QQ 邮箱",
	"docs.qq.com":         "腾讯文档",
	"meeting.qq.com":      "腾讯会议",
	"y.qq.com":            "QQ 音乐",
	"gtimg.com":           "腾讯图片",
	"qpic.cn":             "腾讯图片",
	"qlogo.cn":            "腾讯头像",
	"tencent.com":         "腾讯",
	"tencentcloudapi.com": "腾讯云",
	"myqcloud.com":        "腾讯云",
	"weixin.qq.com.cn":    "微信",
	"wechat.com":          "微信",
	"taobao.com":          "淘宝",
	"tmall.com":           "天猫",
	"alicdn.com":          "阿里 CDN",
	"alipay.com":          "支付宝",
	"alibaba.com":         "阿里巴巴",
	"1688.com":            "1688",
	"aliyun.com":          "阿里云",
	"aliyuncs.com":        "阿里云",
	"alikunlun.com":       "阿里 CDN",
	"aliyundrive.com":     "阿里云盘",
	"alipan.com":          "阿里云盘",
	"dingtalk.com":        "钉钉",
	"amap.com":            "高德地图",
	"autonavi.com":        "高德地图",
	"ele.me":              "饿了么",
	"youku.com":           "优酷",
	"iqiyi.com":           "爱奇艺",
	"qiyi.com":            "爱奇艺",
	"bilibili.com":        "哔哩哔哩",
	"hdslb.com":           "哔哩哔哩",
	"bilivideo.com":       "哔哩哔哩",
	"douyin.com":          "抖音",
	"douyinpic.com":       "抖音",
	"iesdouyin.com":       "抖音",
	"kuaishou.com":        "快手",
	"xiaohongshu.com":     "小红书",
	"xhscdn.com":          "小红书",
	"weibo.com":           "微博",
	"sina.com.cn":         "新浪",
	"sinaimg.cn":          "新浪图片",
	"weibocdn.com":        "微博",
	"zhihu.com":           "知乎",
	"zhimg.com":           "知乎",
	"douban.com":          "豆瓣",
	"jd.com":              "京东",
	"360buyimg.com":       "京东",
	"pinduoduo.com":       "拼多多",
	"yangkeduo.com":       "拼多多",
	"meituan.com":         "美团",
	"meituan.net":         "美团",
	"dianping.com":        "大众点评",
	"ctrip.com":           "携程",
	"qunar.com":           "去哪儿",
	"163.com":             "网易",
	"126.com":             "网易邮箱",
	"126.net":             "网易",
	"netease.com":         "网易",
	"music.163.com":       "网易云音乐",
	"126.net.cn":          "网易",
	"sohu.com":            "搜狐",
	"ifeng.com":           "凤凰网",
	"people.com.cn":       "人民网",
	"xinhuanet.com":       "新华网",
	"cctv.com":            "央视网",
	"csdn.net":            "CSDN",
	"juejin.cn":           "掘金",
	"cnblogs.com":         "博客园",
	"oschina.net":         "开源中国",
	"gitee.com":           "Gitee",
	"51cto.com":           "51CTO",
	"huawei.com":          "华为",
	"hicloud.com":         "华为云",
	"xiaomi.com":          "小米",
	"mi.com":              "小米",
	"oppo.com":            "OPPO",
	"vivo.com":            "vivo",
	"bytedance.com":       "字节跳动",
	"toutiao.com":         "今日头条",
	"ixigua.com":          "西瓜视频",
	"feishu.cn":           "飞书",
	"larksuite.com":       "飞书",
	"wps.cn":              "WPS",
	"kdocs.cn":            "金山文档",
	"ximalaya.com":        "喜马拉雅",
	"zhihu.com.cn":        "知乎",
	"v2ex.com":            "V2EX",
	"hupu.com":            "虎扑",
	"nga.cn":              "NGA",
	"115.com":             "115 网盘",
	"quark.cn":            "夸克",
	"miui.com":            "MIUI",
	"qcloud.com":          "腾讯云",
	"189.cn":              "天翼云",
	"10010.com":           "联通",
	"10086.cn":            "中国移动",
	"12306.cn":            "铁路 12306",
	"icbc.com.cn":         "工商银行",
	"ccb.com":             "建设银行",
	"alibaba-inc.com":     "阿里巴巴",
	"smzdm.com":           "什么值得买",
	"zhaopin.com":         "智联招聘",
	"lagou.com":           "拉勾",
	"zhipin.com":          "Boss 直聘",
	"sspai.com":           "少数派",
	"36kr.com":            "36 氪",
	"ifanr.com":           "爱范儿",

	// ---- 境外常用 ----
	"google.com":            "谷歌",
	"gstatic.com":           "谷歌静态资源",
	"googleapis.com":        "谷歌 API",
	"googleusercontent.com": "谷歌",
	"googlevideo.com":       "YouTube 视频",
	"gmail.com":             "Gmail",
	"youtube.com":           "YouTube",
	"ytimg.com":             "YouTube",
	"ggpht.com":             "YouTube",
	"googlemail.com":        "Gmail",
	"android.com":           "Android",
	"github.com":            "GitHub",
	"githubusercontent.com": "GitHub",
	"githubassets.com":      "GitHub",
	"ghcr.io":               "GitHub 容器镜像",
	"gitlab.com":            "GitLab",
	"gist.github.com":       "GitHub Gist",
	"openai.com":            "OpenAI",
	"chatgpt.com":           "ChatGPT",
	"oaistatic.com":         "ChatGPT 静态资源",
	"oaiusercontent.com":    "ChatGPT",
	"anthropic.com":         "Anthropic",
	"claude.ai":             "Claude",
	"x.com":                 "X（推特）",
	"twitter.com":           "X（推特）",
	"twimg.com":             "X 图片",
	"t.co":                  "X 短链",
	"facebook.com":          "Facebook",
	"fbcdn.net":             "Facebook",
	"instagram.com":         "Instagram",
	"cdninstagram.com":      "Instagram",
	"whatsapp.com":          "WhatsApp",
	"whatsapp.net":          "WhatsApp",
	"telegram.org":          "Telegram",
	"t.me":                  "Telegram",
	"telegram-cdn.org":      "Telegram",
	"tdesktop.com":          "Telegram",
	"discord.com":           "Discord",
	"discordapp.com":        "Discord",
	"discordapp.net":        "Discord",
	"reddit.com":            "Reddit",
	"redd.it":               "Reddit",
	"redditmedia.com":       "Reddit",
	"wikipedia.org":         "维基百科",
	"wikimedia.org":         "维基媒体",
	"apple.com":             "苹果",
	"icloud.com":            "iCloud",
	"mzstatic.com":          "App Store",
	"microsoft.com":         "微软",
	"windowsupdate.com":     "Windows 更新",
	"live.com":              "微软账号",
	"office.com":            "Office",
	"office365.com":         "Office 365",
	"sharepoint.com":        "SharePoint",
	"azure.com":             "Azure",
	"msftconnecttest.com":   "Windows 联网检测",
	"msftncsi.com":          "Windows 联网检测",
	"bing.com":              "必应",
	"msn.com":               "MSN",
	"amazon.com":            "亚马逊",
	"amazonaws.com":         "亚马逊云 AWS",
	"awsstatic.com":         "亚马逊云 AWS",
	"cloudfront.net":        "AWS CloudFront",
	"netflix.com":           "Netflix",
	"nflxvideo.net":         "Netflix",
	"spotify.com":           "Spotify",
	"scdn.co":               "Spotify",
	"steampowered.com":      "Steam",
	"steamstatic.com":       "Steam",
	"steamcommunity.com":    "Steam 社区",
	"epicgames.com":         "Epic 游戏",
	"roblox.com":            "Roblox",
	"twitch.tv":             "Twitch",
	"ttvnw.net":             "Twitch",
	"cloudflare.com":        "Cloudflare",
	"cloudflare-dns.com":    "Cloudflare DNS",
	"cfdata.org":            "Cloudflare",
	"akamai.net":            "Akamai CDN",
	"akamaized.net":         "Akamai CDN",
	"fastly.net":            "Fastly CDN",
	"jsdelivr.net":          "jsDelivr CDN",
	"unpkg.com":             "unpkg CDN",
	"npmjs.com":             "npm",
	"npmjs.org":             "npm",
	"pypi.org":              "PyPI",
	"python.org":            "Python",
	"docker.com":            "Docker",
	"docker.io":             "Docker Hub",
	"stackoverflow.com":     "Stack Overflow",
	"stackexchange.com":     "Stack Exchange",
	"medium.com":            "Medium",
	"notion.so":             "Notion",
	"notion.site":           "Notion",
	"figma.com":             "Figma",
	"slack.com":             "Slack",
	"zoom.us":               "Zoom",
	"adobe.com":             "Adobe",
	"dropbox.com":           "Dropbox",
	"paypal.com":            "PayPal",
	"stripe.com":            "Stripe",
	"yahoo.com":             "雅虎",
	"duckduckgo.com":        "DuckDuckGo",
	"proton.me":             "Proton",
	"protonmail.com":        "ProtonMail",
	"mozilla.org":           "Mozilla",
	"firefox.com":           "Firefox",
	"nginx.org":             "nginx",
	"golang.org":            "Go 语言",
	"go.dev":                "Go 语言",
	"rust-lang.org":         "Rust",
	"nodejs.org":            "Node.js",
	"jetbrains.com":         "JetBrains",
	"vercel.com":            "Vercel",
	"netlify.com":           "Netlify",
	"digitalocean.com":      "DigitalOcean",
	"linode.com":            "Linode",
	"vultr.com":             "Vultr",
	"hetzner.com":           "Hetzner",
	"namecheap.com":         "Namecheap",
	"godaddy.com":           "GoDaddy",
	"speedtest.net":         "Speedtest",
	"ip.sb":                 "IP.SB",
	"ipleak.net":            "IPLeak",
	"cloudflareclient.com":  "Cloudflare WARP",
	"warp.dev":              "Cloudflare WARP",
	"openwrt.org":           "OpenWrt",
	"archlinux.org":         "Arch Linux",
	"ubuntu.com":            "Ubuntu",
	"debian.org":            "Debian",
	"kernel.org":            "Linux 内核",
	"github.io":             "GitHub Pages",
	"gstatic.cn":            "谷歌静态资源",
	"quora.com":             "Quora",
	"pinterest.com":         "Pinterest",
	"tumblr.com":            "Tumblr",
	"linkedin.com":          "LinkedIn",
	"tiktok.com":            "TikTok",
	"tiktokcdn.com":         "TikTok",
	"byteoversea.com":       "TikTok",
	"hulu.com":              "Hulu",
	"disneyplus.com":        "Disney+",
	"hbomax.com":            "HBO Max",
	"primevideo.com":        "Prime Video",
	"deepl.com":             "DeepL",
	"translate.google.com":  "谷歌翻译",
	"archive.org":           "互联网档案馆",
	"patreon.com":           "Patreon",
	"bbc.com":               "BBC",
	"bbc.co.uk":             "BBC",
	"cnn.com":               "CNN",
	"nytimes.com":           "纽约时报",
	"theguardian.com":       "卫报",
	"reuters.com":           "路透社",
	"bloomberg.com":         "彭博",
}

// hostSuffixes 预热一份后缀匹配用的最大深度：
// a.b.c.example.com 最多退 3 级（a.b.c.example.com → b.c.example.com → c.example.com → example.com）。
const hostMaxSuffixDepth = 4

// normalizeHost 把客户端上报的目标归一化成「小写、无协议、无端口、无路径」的形式。
// 返回空串表示这条目标不该记录（空、非法）。
func normalizeHost(raw string) string {
	h := strings.TrimSpace(strings.ToLower(raw))
	if h == "" {
		return ""
	}
	// 某些内核会把整个 URL 塞进 Domain 字段，这里兜一层
	if i := strings.Index(h, "://"); i >= 0 {
		h = h[i+3:]
	}
	if i := strings.IndexAny(h, "/?#"); i >= 0 {
		h = h[:i]
	}
	if i := strings.LastIndex(h, "@"); i >= 0 {
		h = h[i+1:] // 去掉 user:pass@
	}
	if h == "" {
		return ""
	}
	if strings.HasPrefix(h, "[") {
		// [2001:db8::1]:443 → 2001:db8::1
		if j := strings.Index(h, "]"); j > 0 {
			h = h[1:j]
		}
	} else if strings.Count(h, ":") == 1 {
		// host:port → host（裸 IPv6 有多个冒号，上面 Count != 1，不会被误切）
		idx := strings.LastIndex(h, ":")
		port := h[idx+1:]
		if port != "" && allDigits(port) {
			h = h[:idx]
		}
	}
	h = strings.TrimSuffix(h, ".")
	if len(h) > 253 {
		h = h[:253]
	}
	return h
}

func allDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(s) > 0
}

// hostLabel 返回可读名称；识别不了返回空串（前端回退显示原始域名/IP）。
func hostLabel(host string) string {
	h := host
	for i := 0; i < hostMaxSuffixDepth && h != ""; i++ {
		if label, ok := hostLabels[h]; ok {
			return label
		}
		j := strings.IndexByte(h, '.')
		if j < 0 {
			break
		}
		h = h[j+1:]
	}
	return ""
}
