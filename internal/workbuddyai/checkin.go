package workbuddyai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"wild-work/internal/auth"
	"wild-work/internal/provider"
)

// Only a route-level 404 permits trying the other billing prefix.
// A timeout after submission must not cause a second claim.
type checkinData struct {
	Active         *bool
	TodayCheckedIn *bool
	Credit         *int64
	TodayCredit    *int64
	DailyCredit    *int64
	BonusCredit    *int64
	TomorrowCredit *int64
	StreakDays     *int64
	CumulativeDays *int64
	Milestones     []struct {
		Days, Credit int64
		Claimed      bool
	}
}

func (v *checkinData) decode(raw json.RawMessage) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return err
	}
	for k, val := range obj {
		if strings.Contains(k, "_") {
			delete(obj, k)
			obj[strings.ReplaceAll(k, "_", "")] = val
		}
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

type checkinResponse struct {
	Code         *int
	Message, Msg string
	Data         json.RawMessage
}

func (c *Client) billingCheckin(a *auth.Auth, endpoint string) (checkinData, provider.CheckinStatus, error) {
	var data checkinData
	for _, prefix := range []string{"", "/v2"} {
		req, err := http.NewRequest(http.MethodPost, c.base()+prefix+endpoint, strings.NewReader("{}"))
		if err != nil {
			return data, provider.CheckinError, err
		}
		billingHeaders(req, a)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return data, provider.CheckinError, err
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return data, provider.CheckinError, err
		}
		status := resp.StatusCode
		if status == 404 && prefix == "" {
			continue
		}
		var env checkinResponse
		parseErr := json.Unmarshal(raw, &env)
		msg := strings.ToLower(env.Message + " " + env.Msg)
		code := -1
		if env.Code != nil {
			code = *env.Code
		}
		if status == 401 || Classify(status, msg) == provider.ErrSessionDead {
			return data, provider.CheckinError, &provider.Error{Kind: provider.ErrSessionDead, Status: status, Msg: "国际版签到登录已失效"}
		}
		if parseErr == nil && status >= 200 && status < 300 && (code == 0 || code == 200) {
			if len(env.Data) > 0 && data.decode(env.Data) != nil {
				return data, provider.CheckinError, fmt.Errorf("国际版签到响应字段异常")
			}
			return data, "", nil
		}
		if status == 400 || status == 200 {
			if strings.Contains(msg, "失败") || strings.Contains(msg, "错误") || strings.Contains(msg, "failed") || strings.Contains(msg, "invalid") {
				return data, provider.CheckinError, fmt.Errorf("国际版签到错误 HTTP %d，业务码 %d", status, code)
			}
			for _, s := range []string{"未开启", "未开放", "已过期", "已结束", "inactive", "not active", "not open"} {
				if strings.Contains(msg, s) {
					return data, provider.CheckinNoCampaign, nil
				}
			}
			if endpoint == EpDailyCheckin && (strings.Contains(msg, "今天已签到") || strings.Contains(msg, "今日已签到") || strings.Contains(msg, "已经签到") || strings.Contains(msg, "already checked in") || strings.Contains(msg, "already signed in") || strings.TrimSpace(msg) == "已签到") {
				return data, provider.CheckinAlready, nil
			}
		}
		return data, provider.CheckinError, fmt.Errorf("国际版签到接口 HTTP %d，业务码 %d", status, code)
	}
	return data, provider.CheckinError, fmt.Errorf("国际版签到接口不可用")
}

func (d checkinData) summary() string {
	var parts []string
	if d.StreakDays != nil {
		parts = append(parts, fmt.Sprintf("连签%d天", *d.StreakDays))
	}
	if d.CumulativeDays != nil {
		parts = append(parts, fmt.Sprintf("累计%d天", *d.CumulativeDays))
	}
	if d.BonusCredit != nil && *d.BonusCredit > 0 {
		parts = append(parts, fmt.Sprintf("额外奖励%d", *d.BonusCredit))
	}
	if d.TomorrowCredit != nil {
		parts = append(parts, fmt.Sprintf("明日%d", *d.TomorrowCredit))
	}
	for _, m := range d.Milestones {
		if !m.Claimed && m.Days > 0 && m.Credit > 0 {
			parts = append(parts, fmt.Sprintf("%d天奖励%d", m.Days, m.Credit))
		}
	}
	return strings.Join(parts, " · ")
}

var _ provider.CheckinReporter = (*Client)(nil)

// Serialize scheduled and manual actions for a single account.
func (c *Client) DailyCheckinReport(a *auth.Auth) (provider.CheckinReport, error) {
	lock, _ := c.checkinLocks.LoadOrStore(a.UID, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	empty := provider.CheckinReport{Status: provider.CheckinNoCampaign, Msg: "无可用签到活动"}
	failed := provider.CheckinReport{Status: provider.CheckinError}
	d, state, err := c.billingCheckin(a, EpCheckinActivity)
	if err != nil {
		return failed, err
	}
	if state == provider.CheckinNoCampaign || d.Active != nil && !*d.Active {
		return empty, nil
	}
	if d.TodayCheckedIn == nil {
		return failed, fmt.Errorf("国际版签到状态缺少今日标记")
	}
	already := func(v checkinData) provider.CheckinReport {
		msg := "今日已签到"
		if v.TodayCredit != nil && *v.TodayCredit > 0 {
			msg += fmt.Sprintf(" · 今日%d积分", *v.TodayCredit)
		}
		if s := v.summary(); s != "" {
			msg += " · " + s
		}
		return provider.CheckinReport{Status: provider.CheckinAlready, Msg: msg}
	}
	if *d.TodayCheckedIn {
		return already(d), nil
	}
	receipt, state, err := c.billingCheckin(a, EpDailyCheckin)
	if err != nil {
		return failed, err
	}
	if state == provider.CheckinNoCampaign {
		return empty, nil
	}
	if state == provider.CheckinAlready {
		return already(checkinData{}), nil
	}
	if receipt.TodayCheckedIn != nil && !*receipt.TodayCheckedIn {
		return failed, fmt.Errorf("国际版签到尚未确认")
	}
	// Receipt amount only. A preview, balance or milestone is not a grant.
	r := provider.CheckinReport{Status: provider.CheckinClaimed, Msg: "签到成功"}
	amount := receipt.Credit
	if amount == nil {
		amount = receipt.TodayCredit
	}
	if amount != nil && *amount > 0 {
		r.Amount = *amount
		r.Msg += fmt.Sprintf(" +%d积分", *amount)
	}
	if s := receipt.summary(); s != "" {
		r.Msg += " · " + s
	}
	return r, nil
}
func (c *Client) DailyCheckin(a *auth.Auth) error {
	r, err := c.DailyCheckinReport(a)
	if err != nil {
		return err
	}
	if r.Status.Retryable() {
		return fmt.Errorf("%s", r.Msg)
	}
	return nil
}
