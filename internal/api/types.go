package api

// 登录响应（解密后）
type LoginData struct {
	UID      string `json:"uid"`
	Username string `json:"username"`
	Nickname string `json:"nickname"`
	S        string `json:"s"`        // AVS Cookie 值（旧接口）
	JWTToken string `json:"jwttoken"` // 新接口 Bearer token
	Level    int    `json:"level"`
}

// 每日任务项
type DailyTask struct {
	ID    string `json:"id"`
	Year  string `json:"year"`
	Month string `json:"month"`
}

// 每日任务列表响应（解密后）
type DailyListData struct {
	List []DailyTask `json:"list"`
}

// 签到响应（解密后）
type DailyChkData struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Msg     string `json:"msg"`
}
