package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/jm-automation/internal/client"
	"github.com/INKCR0W/jm-automation/internal/logtest"
	"github.com/INKCR0W/jm-automation/pkg/crypto"
)

func TestDailyCheckInResponse(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		plaintext string
		wantErr   string
		wantMsg   string
	}{
		{name: "缺少 data", status: http.StatusOK, body: `{"code":200}`, wantErr: "缺少 data"},
		{name: "data 为空字符串", status: http.StatusOK, body: `{"code":200,"data":""}`, wantErr: "缺少 data"},
		{name: "data 为 null", status: http.StatusOK, body: `{"code":200,"data":null}`, wantErr: "缺少 data"},
		{name: "HTTP 失败", status: http.StatusForbidden, body: `{"code":200,"data":"","errorMsg":"请先登录"}`, wantErr: `status=403, errorMsg="请先登录"`},
		{name: "业务失败", status: http.StatusOK, body: `{"code":403,"data":"","errorMsg":"签到被拒绝"}`, wantErr: "签到被拒绝"},
		{name: "加密数据损坏", status: http.StatusOK, body: `{"code":200,"data":"invalid!"}`, wantErr: "解密响应数据失败"},
		{name: "非空响应", status: http.StatusOK, plaintext: `{"msg":"今天已经签到过了"}`, wantMsg: "今天已经签到过了"},
		{name: "未知提示", status: http.StatusOK, plaintext: `{"msg":"活动维护中"}`, wantMsg: "活动维护中"},
		{name: "写明失败但提示已签到", status: http.StatusOK, plaintext: `{"success":false,"msg":"今天已經簽到過了"}`, wantMsg: "今天已經簽到過了"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != PathDailyChk {
					t.Errorf("收到非预期请求 %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}

				body := tc.body
				if tc.plaintext != "" {
					ts, _, _ := strings.Cut(r.Header.Get("tokenparam"), ",")
					key := crypto.MD5Hex(ts + crypto.AppDataSecret)
					data := encryptECB(t, []byte(tc.plaintext), []byte(key))
					body = fmt.Sprintf(`{"code":200,"data":%q}`, data)
				}

				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if _, err := w.Write([]byte(body)); err != nil {
					t.Errorf("写入响应失败: %v", err)
				}
			}))
			defer srv.Close()

			c, err := client.NewEphemeral(t.Context(), client.NewDomainPool([]string{srv.URL}), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			result, err := NewCheckInAPI(c, "test-user", time.UTC).DailyCheckIn(context.Background(), "test-daily")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || result == nil || !result.Success || result.Msg != tc.wantMsg {
				t.Fatalf("result = %+v, err = %v, want success with msg %q", result, err, tc.wantMsg)
			}
		})
	}
}

func TestClassifyCheckInMessage(t *testing.T) {
	for _, tc := range []struct {
		msg         string
		wantChecked bool
		wantReward  bool
	}{
		{msg: "今天已经签到过了", wantChecked: true},
		{msg: "今天已經簽到過了", wantChecked: true},
		{msg: "Jcoin:10 EXP:10", wantReward: true},
		{msg: "活动维护中"},
	} {
		if checked, reward := isAlreadyCheckedIn(tc.msg), isCheckInReward(tc.msg); checked != tc.wantChecked || reward != tc.wantReward {
			t.Errorf("%q: checked = %t, reward = %t, want %t, %t", tc.msg, checked, reward, tc.wantChecked, tc.wantReward)
		}
	}
}

func TestCheckInResultIsLogged(t *testing.T) {
	for _, tc := range []struct {
		name      string
		plaintext string
		wantLevel string
		wantText  string
	}{
		{name: "已经签到", plaintext: `{"msg":"今天已經簽到過了"}`, wantLevel: "INFO", wantText: "今天已经签到过了"},
		{name: "签到奖励", plaintext: `{"msg":"Jcoin:10 EXP:10"}`, wantLevel: "INFO", wantText: `签到成功	{"result": "Jcoin:10 EXP:10"}`},
		{name: "未知提示", plaintext: `{"msg":"活动维护中"}`, wantLevel: "WARN", wantText: `签到返回了未知提示，按成功处理	{"result": "活动维护中"}`},
		{name: "没有 msg 的成功", plaintext: `{"success":true,"message":"完成"}`, wantLevel: "INFO", wantText: `签到成功	{"message": "完成"}`},
		{name: "没有 msg 的失败", plaintext: `{"success":false,"message":"活动已结束"}`, wantLevel: "WARN", wantText: `签到失败	{"message": "活动已结束"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readLog := logtest.Capture(t, "info")
			if _, err := parseDailyCheckInResponse(tc.plaintext); err != nil {
				t.Fatal(err)
			}
			got := readLog()
			if strings.Count(got, "\n") != 1 || !strings.Contains(got, "\t"+tc.wantLevel+"\t") || !strings.Contains(got, tc.wantText) {
				t.Fatalf("log = %q, want one %s line with %q", got, tc.wantLevel, tc.wantText)
			}
		})
	}
}

func TestCheckInFallsBackToTasksOfPreviousYear(t *testing.T) {
	// 此时 UTC 还是 2000 年，东八区已经是 2001 年
	startAt := time.Date(2000, 12, 31, 16, 30, 0, 0, time.UTC)
	beijing := time.FixedZone("UTC+8", 8*60*60)

	for _, tc := range []struct {
		name         string
		location     *time.Location
		lists        map[string]string // 各年的任务列表，没有写的年份返回空 data
		lastDomain   http.HandlerFunc  // 不为空时排在正常域名后面
		want         []string          // 每个请求的路径，以及其中的年份或 daily_id
		wantErr      []string
		wantFallback bool
	}{
		{
			name:     "current year has tasks",
			location: beijing,
			lists:    map[string]string{"2000": `{"list":[{"id":"december"}]}`, "2001": `{"list":[{"id":"january"},{"id":"february"}]}`},
			want:     []string{PathDailyList + " 2001", PathDailyChk + " february"},
		},
		{
			name:         "only the previous year has tasks",
			location:     beijing,
			lists:        map[string]string{"2000": `{"list":[{"id":"november"},{"id":"december"}]}`},
			want:         append(slices.Repeat([]string{PathDailyList + " 2001"}, 3), PathDailyList+" 2000", PathDailyChk+" december"),
			wantFallback: true,
		},
		{
			name:         "current year has an empty list",
			location:     beijing,
			lists:        map[string]string{"2000": `{"list":[{"id":"november"},{"id":"december"}]}`, "2001": `{"list":[]}`},
			want:         append(slices.Repeat([]string{PathDailyList + " 2001"}, 3), PathDailyList+" 2000", PathDailyChk+" december"),
			wantFallback: true,
		},
		{
			name:     "another domain is broken when the current year has no tasks",
			location: beijing,
			lists:    map[string]string{"2000": `{"list":[{"id":"december"}]}`},
			lastDomain: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(530)
			},
			want:         append(slices.Repeat([]string{PathDailyList + " 2001"}, 3), PathDailyList+" 2000", PathDailyChk+" december"),
			wantFallback: true,
		},
		{
			name:     "new year has not started in the configured timezone",
			location: time.UTC,
			lists:    map[string]string{"2000": `{"list":[{"id":"november"},{"id":"december"}]}`},
			want:     []string{PathDailyList + " 2000", PathDailyChk + " december"},
		},
		{
			name:         "neither year has tasks",
			location:     beijing,
			want:         append(slices.Repeat([]string{PathDailyList + " 2001"}, 3), slices.Repeat([]string{PathDailyList + " 2000"}, 3)...),
			wantErr:      []string{"已重试3次", "2000 年没有取到签到任务", "缺少 data"},
			wantFallback: true,
		},
		{
			name:         "list of the previous year is invalid",
			location:     beijing,
			lists:        map[string]string{"2000": `["not a task list"]`, "2001": `{"list":[]}`},
			want:         append(slices.Repeat([]string{PathDailyList + " 2001"}, 3), slices.Repeat([]string{PathDailyList + " 2000"}, 3)...),
			wantErr:      []string{"2001 年没有取到签到任务", "登录状态", "已重试3次", "解析任务列表失败"},
			wantFallback: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readLog := logtest.Capture(t, "info")
			var mu sync.Mutex
			var got []string
			record := func(r *http.Request, field string) string {
				value := r.PostFormValue(field)
				mu.Lock()
				defer mu.Unlock()
				got = append(got, r.URL.Path+" "+value)
				return value
			}
			var requests requestRecorder
			domain := requests.start(t, "domain", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == PathDailyList {
					list, ok := tc.lists[record(r, "data")]
					if !ok {
						writeRoutingResponse(t, w, `{"code":200,"data":null}`)
						return
					}
					writeEncryptedRoutingResponse(t, w, r, list)
					return
				}
				record(r, "daily_id")
				writeEncryptedRoutingResponse(t, w, r, `{"msg":"Jcoin:10 EXP:10"}`)
			})

			domains := []string{domain}
			if tc.lastDomain != nil {
				domains = append(domains, requests.start(t, "last", tc.lastDomain))
			}

			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(startAt))
				err := NewCheckInAPI(newRoutingTestClient(t, domains...), "test-user", tc.location).PerformCheckIn(t.Context())
				if (err != nil) != (len(tc.wantErr) > 0) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error = %q, want it to mention %q", err, want)
					}
				}
			})

			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(got, tc.want) {
				t.Errorf("requests = %q, want %q", got, tc.want)
			}
			if log := readLog(); strings.Contains(log, `改取上一年的	{"year": 2000}`) != tc.wantFallback {
				t.Errorf("log = %q, want fallback logged: %t", log, tc.wantFallback)
			}
		})
	}
}

func TestEmptyCheckInResultReturnsError(t *testing.T) {
	for _, plaintext := range []string{`{}`, `null`, ``, `{"success":false}`} {
		want := fmt.Sprintf("(原始数据: %s)", plaintext)
		if result, err := parseDailyCheckInResponse(plaintext); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: result = %+v, err = %v, want error containing %q", plaintext, result, err, want)
		}
	}
}

func TestPerformCheckInRetriesResponseWithoutData(t *testing.T) {
	var checkIns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		plaintext := `{"list":[{"id":"test-daily"}]}`
		if r.URL.Path == PathDailyChk {
			if checkIns.Add(1) == 1 {
				_, _ = fmt.Fprint(w, `{"code":200,"data":""}`)
				return
			}
			plaintext = `{"msg":"今天已经签到过了"}`
		}
		ts, _, _ := strings.Cut(r.Header.Get("tokenparam"), ",")
		data := encryptECB(t, []byte(plaintext), []byte(crypto.MD5Hex(ts+crypto.AppDataSecret)))
		_, _ = fmt.Fprintf(w, `{"code":200,"data":%q}`, data)
	}))
	defer srv.Close()
	// 客户端读着空闲连接时 synctest 的时间不会前进，所以每次响应后都断开
	srv.Config.SetKeepAlivesEnabled(false)

	synctest.Test(t, func(t *testing.T) {
		c, err := client.NewEphemeral(t.Context(), client.NewDomainPool([]string{srv.URL}), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if err := NewCheckInAPI(c, "test-user", time.UTC).PerformCheckIn(t.Context()); err != nil {
			t.Errorf("PerformCheckIn returned %v, want success after retry", err)
		}
	})
	if got := checkIns.Load(); got != 2 {
		t.Errorf("check-in requests = %d, want 2", got)
	}
}

func TestCheckInRequestsMoveOnFromInvalidResponse(t *testing.T) {
	getList := func(ctx context.Context, a *CheckInAPI) error {
		list, err := a.GetDailyList(ctx, 2026)
		if err == nil && (len(list.List) != 1 || list.List[0].ID != "current-task") {
			return fmt.Errorf("daily list = %+v, want the valid one", list)
		}
		return err
	}
	checkIn := func(ctx context.Context, a *CheckInAPI) error {
		result, err := a.DailyCheckIn(ctx, "current-task")
		if err == nil && !result.Success {
			return fmt.Errorf("check-in result = %+v, want success", result)
		}
		return err
	}
	for _, tc := range []struct {
		name      string
		path      string
		call      func(context.Context, *CheckInAPI) error
		status    int
		body      string
		plaintext string
	}{
		{name: "list without data", path: PathDailyList, call: getList, status: http.StatusOK, body: `{"code":200,"data":""}`},
		{name: "list with unexpected plaintext", path: PathDailyList, call: getList, status: http.StatusOK, plaintext: `["not a task list"]`},
		{name: "list with another type", path: PathDailyList, call: getList, status: http.StatusOK, plaintext: `{"list":"none"}`},
		{name: "list field missing", path: PathDailyList, call: getList, status: http.StatusOK, plaintext: `{}`},
		{name: "list field null", path: PathDailyList, call: getList, status: http.StatusOK, plaintext: `{"list":null}`},
		{name: "list plaintext null", path: PathDailyList, call: getList, status: http.StatusOK, plaintext: `null`},
		{name: "empty list", path: PathDailyList, call: getList, status: http.StatusOK, plaintext: `{"list":[]}`},
		{name: "last task without an ID", path: PathDailyList, call: getList, status: http.StatusOK, plaintext: `{"list":[{"id":"task"},{"month":"1"}]}`},
		{name: "check-in with a failure text", path: PathDailyChk, call: checkIn, status: http.StatusOK, plaintext: `{"success":false,"msg":"签到失败"}`},
		{name: "check-in reported as unsuccessful", path: PathDailyChk, call: checkIn, status: http.StatusOK, plaintext: `{"success":false,"message":"closed"}`},
		{name: "check-in without data", path: PathDailyChk, call: checkIn, status: http.StatusOK, body: `{"code":200,"data":""}`},
		{name: "check-in with an empty result", path: PathDailyChk, call: checkIn, status: http.StatusOK, plaintext: `{}`},
		{name: "check-in plaintext null", path: PathDailyChk, call: checkIn, status: http.StatusOK, plaintext: `null`},
		{name: "check-in answered with plain text", path: PathDailyChk, call: checkIn, status: 530, body: "error code: 1016"},
		{name: "check-in with unexpected plaintext", path: PathDailyChk, call: checkIn, status: http.StatusOK, plaintext: `["not a result"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests requestRecorder
			first := requests.start(t, "first", func(w http.ResponseWriter, r *http.Request) {
				if tc.plaintext != "" {
					writeEncryptedRoutingResponse(t, w, r, tc.plaintext)
					return
				}
				w.WriteHeader(tc.status)
				writeRoutingResponse(t, w, tc.body)
			})
			second := requests.start(t, "second", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == PathDailyList {
					writeEncryptedRoutingResponse(t, w, r, `{"list":[{"id":"current-task"}]}`)
					return
				}
				writeEncryptedRoutingResponse(t, w, r, `{"msg":"Jcoin:10 EXP:10"}`)
			})

			if err := tc.call(t.Context(), NewCheckInAPI(newRoutingTestClient(t, first, second), "test-user", time.UTC)); err != nil {
				t.Fatal(err)
			}
			requests.assert(t, "first "+tc.path, "second "+tc.path)

			requests = requestRecorder{}
			err := tc.call(t.Context(), NewCheckInAPI(newRoutingTestClient(t, first), "test-user", time.UTC))
			if err == nil {
				t.Fatal("invalid response was accepted when no other domain is available")
			}
			requests.assert(t, "first "+tc.path)
		})
	}
}

func TestUnsuccessfulCheckInStopsAfterTwoDomains(t *testing.T) {
	var requests requestRecorder
	unsuccessful := func(w http.ResponseWriter, r *http.Request) {
		writeEncryptedRoutingResponse(t, w, r, `{"success":false,"message":"closed"}`)
	}
	first, second, untried := requests.start(t, "first", unsuccessful), requests.start(t, "second", unsuccessful), requests.start(t, "untried", unsuccessful)
	c := newRoutingTestClient(t, first, second, untried)

	_, err := NewCheckInAPI(c, "test-user", time.UTC).DailyCheckIn(t.Context(), "task")
	var rejection *client.RejectionError
	if !errors.As(err, &rejection) || rejection.Message != "closed" || !strings.Contains(err.Error(), "没有给出成功结果") {
		t.Fatalf("error = %v, want a rejection with the upstream message", err)
	}
	requests.assert(t, "first "+PathDailyChk, "second "+PathDailyChk)
	if c.BaseURL() != first {
		t.Fatalf("preferred domain = %s, want it unchanged", c.BaseURL())
	}
}

func TestPerformCheckInRetriesThreeTimesWhenEveryDomainFails(t *testing.T) {
	var requests requestRecorder
	fail := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(530)
		writeRoutingResponse(t, w, "error code: 1016")
	}
	first, second := requests.start(t, "first", fail), requests.start(t, "second", fail)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := NewCheckInAPI(newRoutingTestClient(t, first, second), "test-user", time.UTC).PerformCheckIn(t.Context())
		if err == nil {
			t.Fatal("check-in succeeded without a valid response")
		}
		for _, want := range []string{"已重试3次", "2 个 API 域名", second, "status=530"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want it to mention %q", err, want)
			}
		}
		if elapsed := time.Since(start); elapsed != 15*time.Second {
			t.Errorf("retries took %v, want 15s of backoff", elapsed)
		}
	})
	list := []string{"first " + PathDailyList, "second " + PathDailyList}
	requests.assert(t, slices.Repeat(list, 3)...)
}
