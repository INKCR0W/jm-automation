package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/jm-automation/internal/client"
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

			c, err := client.NewEphemeral(t.Context(), srv.URL, time.Second)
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

func TestGetDailyListUsesYearOfConfiguredLocation(t *testing.T) {
	// 真实时区的年份只在元旦前后不同，用偏移一年多的时区让差异随时可见
	const offset = 400 * 24 * time.Hour
	location := time.FixedZone("ahead", int(offset/time.Second))

	var gotYear string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != PathDailyList {
			t.Errorf("收到非预期请求 %s %s", r.Method, r.URL.Path)
		}
		gotYear = r.PostFormValue("data")
		ts, _, _ := strings.Cut(r.Header.Get("tokenparam"), ",")
		data := encryptECB(t, []byte(`{"list":[]}`), []byte(crypto.MD5Hex(ts+crypto.AppDataSecret)))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"code":200,"data":%q}`, data)
	}))
	defer srv.Close()

	c, err := client.NewEphemeral(t.Context(), srv.URL, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewCheckInAPI(c, "test-user", location).GetDailyList(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := strconv.Itoa(time.Now().Add(offset).UTC().Year()); gotYear != want {
		t.Fatalf("year = %q, want %q", gotYear, want)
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
		c, err := client.NewEphemeral(t.Context(), srv.URL, time.Second)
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
