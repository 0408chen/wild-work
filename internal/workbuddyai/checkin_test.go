package workbuddyai

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"wild-work/internal/auth"
	"wild-work/internal/provider"
)

func TestInternationalCheckin(t *testing.T) {
	const open = `{"code":0,"data":{"active":true,"today_checked_in":false,"daily_credit":25}}`
	const status = "/billing/meter/checkin-activity-status"
	const claim = "/billing/meter/daily-checkin"
	type reply struct {
		path string
		http int
		body string
	}
	for _, tc := range []struct {
		name     string
		replies  []reply
		want     provider.CheckinStatus
		amount   int64
		fragment string
	}{
		{"already", []reply{{status, 200, `{"code":0,"data":{"active":true,"today_checked_in":true,"today_credit":25,"streak_days":3,"milestones":[{"days":7,"credit":50,"claimed":false}]}}`}}, provider.CheckinAlready, 0, "7天奖励50"},
		{"claim", []reply{{status, 200, open}, {claim, 200, `{"code":0,"data":{"credit":25,"streak_days":1}}`}}, provider.CheckinClaimed, 25, "连签1天"},
		{"fallback", []reply{{status, 404, ""}, {"/v2" + status, 200, `{"code":200,"data":{"active":true,"todayCheckedIn":false}}`}, {claim, 404, ""}, {"/v2" + claim, 200, `{"code":200,"data":{"todayCredit":30}}`}}, provider.CheckinClaimed, 30, "+30"},
		{"inactive", []reply{{status, 200, `{"code":0,"data":{"active":false}}`}}, provider.CheckinNoCampaign, 0, "无可用"},
		{"closed", []reply{{status, 200, open}, {claim, 400, `{"code":10001,"message":"活动未开启"}`}}, provider.CheckinNoCampaign, 0, "无可用"},
		{"race", []reply{{status, 200, open}, {claim, 400, `{"code":10001,"msg":"今天已签到，请明天再来"}`}}, provider.CheckinAlready, 0, "今日已签到"},
		{"unknown", []reply{{status, 200, open}, {claim, 400, `{"code":10001,"msg":"unknown"}`}}, provider.CheckinError, 0, ""},
		{"no_marker", []reply{{status, 200, `{"code":0,"data":{}}`}}, provider.CheckinError, 0, ""},
		{"auth", []reply{{status, 401, "unauthorized"}}, provider.CheckinError, 0, ""},
		{"timeout", []reply{{status, 200, open}, {claim, 504, "gateway timeout"}}, provider.CheckinError, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if n >= len(tc.replies) {
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(500)
					return
				}
				item := tc.replies[n]
				n++
				if r.Method != "POST" || r.URL.Path != item.path || r.Header.Get("Authorization") != "Bearer fake" || r.Header.Get("X-Domain") != "www.workbuddy.ai" {
					t.Error("incorrect billing request")
				}
				w.WriteHeader(item.http)
				fmt.Fprint(w, item.body)
			}))
			defer srv.Close()
			c := New()
			c.Base = srv.URL
			c.HTTP = srv.Client()
			got, err := c.DailyCheckinReport(&auth.Auth{UID: "test", AccessToken: "fake"})
			if got.Status != tc.want || got.Amount != tc.amount || !strings.Contains(got.Msg, tc.fragment) || n != len(tc.replies) || (err != nil) != (tc.want == provider.CheckinError) {
				t.Fatalf("report=%+v n=%d err=%v", got, n, err)
			}
			if tc.name == "auth" {
				if e, ok := err.(*provider.Error); !ok || e.Kind != provider.ErrSessionDead {
					t.Fatal("lost session signal")
				}
			}
		})
	}
}
