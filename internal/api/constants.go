package api

// API 相关常量

const (
	// APP 版本
	AppVersion = "2.1.15"

	// 远程域名配置
	HostConfigSecret = "diosfjckwpqpdfjkvnqQjsik"

	// API 路径
	PathLogin     = "/login"
	PathFavorite  = "/favorite"
	PathDailyList = "/daily_list/filter"
	PathDailyChk  = "/daily_chk"
	PathSetting   = "/setting"
)

// 远程配置拿不到时的兜底
var DomainAPIList = []string{
	"www.cdnutc.cc",
	"www.cdngwc.net",
	"www.cdngwc.club",
	"www.cdnbtd.net",
}

var HostConfigURLs = []string{
	"https://rup4a04-c02.tos-cn-hongkong.bytepluses.com/newsvr-2025.txt",
	"https://rup4a04-c01.tos-ap-southeast-1.bytepluses.com/newsvr-2025.txt",
	"https://rup4a04-c03.tos-cn-beijing.bytepluses.com.cn/newsvr-2025.txt",
}
