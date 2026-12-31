// 小浣熊每日积分：兼容旧版工作台发放与新版每日领取。空弹窗不证明已领取。
package raccoon

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"wild-work/internal/auth"
	"wild-work/internal/provider"
)

type settingInfoResp struct {
	Code *int `json:"code"`
	Data struct {
		Claim           dailyClaim `json:"daily_point_claim"`
		AvailablePoints int64      `json:"available_points"`
		// PointGrantPopups 本次调用**刚刚触发**的发放提示列表。
		PointGrantPopups []struct {
			Source      string `json:"source"`       // daily / monthly / old_user / new_user / desktop_login
			DisplayName string `json:"display_name"` // 中文展示名，如「每日积分发放」
			Points      int64  `json:"points"`
			ExpireAt    string `json:"expire_at"`
		} `json:"point_grant_popups"`
	} `json:"data"`
}

// FetchSettingInfo 保留旧调用方的余额及弹窗接口。
func (c *Client) FetchSettingInfo(a *auth.Auth) (int64, []GrantPopup, error) {
	info, err := c.checkinSettings(a)
	if err != nil {
		return 0, nil, err
	}
	var grants []GrantPopup
	for _, v := range info.Data.PointGrantPopups {
		grants = append(grants, GrantPopup{Source: v.Source, DisplayName: v.DisplayName, Points: v.Points, ExpireAt: v.ExpireAt})
	}
	return info.Data.AvailablePoints, grants, nil
}

func (c *Client) checkinSettings(a *auth.Auth) (settingInfoResp, error) {
	var out settingInfoResp
	err := c.checkinJSON(a, http.MethodGet, EpOfficeSettingInfo, nil, &out)
	if err == nil && (out.Code == nil || *out.Code != 0) {
		err = errors.New("工作台未返回有效状态")
	}
	return out, err
}

// 只返回固定错误说明，不把上游响应、领取凭据或验证信息带入日志。
func (c *Client) checkinJSON(a *auth.Auth, method, path string, body []byte, out any) error {
	resp, raw, err := c.do(method, c.authBaseURL()+path, a, body)
	if err != nil {
		return errors.New("每日积分请求失败，请检查网络")
	}
	// 部分账号的账单端点会单独返回空 403，不应据此轮换凭据。
	if resp.StatusCode == http.StatusForbidden && strings.Contains(path, "/bills?") {
		return errors.New("积分流水不可用")
	}
	if resp.StatusCode == http.StatusForbidden && path == EpOfficeSettingInfo && len(raw) == 0 {
		return errSettingsUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		return &provider.Error{Kind: Classify(resp.StatusCode, string(raw)), Status: resp.StatusCode, Msg: fmt.Sprintf("每日积分请求失败 HTTP %d", resp.StatusCode)}
	}
	if json.Unmarshal(raw, out) != nil {
		return errors.New("每日积分响应格式异常")
	}
	return nil
}

// GrantPopup 一次发放提示（setting_info 的 point_grant_popups 条目）。
type GrantPopup struct {
	Source      string `json:"source"`
	DisplayName string `json:"display_name"`
	Points      int64  `json:"points"`
	ExpireAt    string `json:"expire_at"`
}

func (c *Client) DailyCheckin(a *auth.Auth) error {
	rep, err := c.DailyCheckinReport(a)
	if err != nil {
		return err
	}
	if rep.Status.Retryable() {
		return fmt.Errorf("raccoon 签到未达成: %s", rep.Msg)
	}
	return nil
}

type dailyClaim struct {
	Enabled   *bool       `json:"enabled"`
	Status    string      `json:"status"`
	Date      string      `json:"business_date"`
	Timestamp json.Number `json:"business_date_timestamp"`
}

var errSettingsUnavailable = errors.New("工作台暂不可用")
var beijingDay = time.FixedZone("UTC+8", 8*3600)

func (d dailyClaim) day() string {
	if ts, err := d.Timestamp.Int64(); err == nil && ts > 0 {
		if ts >= 1e12 {
			ts /= 1000
		}
		return time.Unix(ts, 0).In(beijingDay).Format(time.DateOnly)
	}
	return claimDate(d.Date)
}
func claimDate(s string) string {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.In(beijingDay).Format(time.DateOnly)
	}
	if len(s) >= 10 {
		if _, err := time.Parse(time.DateOnly, s[:10]); err == nil {
			return s[:10]
		}
	}
	return ""
}

func (c *Client) hasTodayGrant(a *auth.Auth, today string) (bool, error) {
	for _, ep := range []string{"/api/web/points/v2/bills", EpPointsBills} {
		var bills struct {
			Code *int `json:"code"`
			Data struct {
				Items []pointsBill `json:"items"`
			} `json:"data"`
		}
		err := c.checkinJSON(a, http.MethodGet, ep+"?paging.limit=100&type=income", nil, &bills)
		var pe *provider.Error
		if asProviderError(err, &pe) && (pe.Kind == provider.ErrSessionDead || pe.Kind == provider.ErrSoftRate) {
			return false, err
		}
		if err != nil || bills.Code == nil || *bills.Code != 0 || bills.Data.Items == nil {
			continue
		}
		for _, b := range bills.Data.Items {
			day := claimDate(b.GrantAt)
			if b.GrantAt == "" {
				day = claimDate(b.CreatedAt)
			}
			if b.BizType == "daily_grant" && b.Points > 0 && day == today {
				return true, nil
			}
		}
		break
	}
	return false, nil
}

const dailyPath = "/api/web/points/v2/daily-claim"

type claimReply struct {
	Code *int `json:"code"`
	Data struct {
		dailyClaim
		Token           string `json:"claim_token"`
		CaptchaRequired *bool  `json:"captcha_required"`
		Granted         int64  `json:"granted_points"`
	} `json:"data"`
}

func dailyReceipt(n int64) provider.CheckinReport {
	return provider.CheckinReport{Status: provider.CheckinClaimed, Amount: n, Msg: fmt.Sprintf("签到成功 +%d", n)}
}
func pendingDaily(msg string) provider.CheckinReport {
	return provider.CheckinReport{Status: provider.CheckinError, Msg: msg}
}

func (c *Client) resolveDaily(a *auth.Auth, info settingInfoResp, today string) (provider.CheckinReport, error) {
	already := provider.CheckinReport{Status: provider.CheckinAlready, Msg: "今日已领取"}
	unknown := pendingDaily("状态未知：未确认今日积分，请稍后复查")
	verify := pendingDaily("待官网验证：请在小浣熊官网用同一账号领取积分，再点签到复查")
	var granted int64
	for _, v := range info.Data.PointGrantPopups {
		if v.Source == "daily" && v.Points > 0 {
			granted += v.Points
		}
	}
	if granted > 0 {
		return dailyReceipt(granted), nil
	}
	d := info.Data.Claim
	if strings.EqualFold(d.Status, "claimed") && d.day() == today {
		return already, nil
	}
	paid, err := c.hasTodayGrant(a, today)
	if err != nil {
		return unknown, err
	}
	if paid {
		return already, nil
	}
	if d.Enabled != nil && !*d.Enabled {
		return pendingDaily("每日领取未开放"), nil
	}
	var prep claimReply
	if err := c.checkinJSON(a, http.MethodPost, dailyPath+"/prepare", []byte("{}"), &prep); err != nil {
		return unknown, err
	}
	if prep.Code == nil {
		return unknown, nil
	}
	if day := prep.Data.day(); day != "" && day != today {
		return unknown, nil
	}
	switch *prep.Code {
	case 1000204:
		return already, nil
	case 1000201:
		return verify, nil
	case 0:
	default:
		return pendingDaily(fmt.Sprintf("领取准备失败，业务码 %d", *prep.Code)), nil
	}
	if prep.Data.Token == "" {
		return unknown, nil
	}
	// 官网通常要求验证码；仅在服务端明确声明免验证时直接领取。
	if prep.Data.CaptchaRequired == nil || *prep.Data.CaptchaRequired {
		return verify, nil
	}
	body, _ := json.Marshal(map[string]string{"claim_token": prep.Data.Token})
	var result claimReply
	if err := c.checkinJSON(a, http.MethodPost, dailyPath, body, &result); err != nil {
		return unknown, err
	}
	if result.Code == nil {
		return unknown, nil
	}
	if day := result.Data.day(); day != "" && day != today {
		return unknown, nil
	}
	switch *result.Code {
	case 1000204:
		return already, nil
	case 1000201:
		return verify, nil
	case 0:
		if result.Data.Status == "claimed" && result.Data.Granted > 0 {
			return dailyReceipt(result.Data.Granted), nil
		}
		if ok, err := c.hasTodayGrant(a, today); err != nil {
			return unknown, err
		} else if ok {
			return already, nil
		}
		return unknown, nil
	default:
		return pendingDaily(fmt.Sprintf("领取失败，业务码 %d", *result.Code)), nil
	}
}

func (c *Client) DailyCheckinReport(a *auth.Auth) (provider.CheckinReport, error) {
	if _, busy := c.dailyBusy.LoadOrStore(a.UID, true); busy {
		return pendingDaily("签到进行中，请稍后复查"), nil
	}
	defer c.dailyBusy.Delete(a.UID)
	info, err := c.checkinSettings(a)
	if errors.Is(err, errSettingsUnavailable) {
		err = nil
	}
	var rep provider.CheckinReport
	if err == nil {
		rep, err = c.resolveDaily(a, info, time.Now().In(beijingDay).Format(time.DateOnly))
	}
	if err != nil {
		rep = pendingDaily(err.Error())
		var pe *provider.Error
		if asProviderError(err, &pe) && pe.Kind == provider.ErrSessionDead {
			rep = provider.CheckinReport{Status: provider.CheckinNoToken, Msg: "登录态失效，待刷新后重试"}
		}
	}
	log.Printf("raccoon checkin setting_info uid=%s status=%s claimed=%t amount=%d msg=%s", a.UID, rep.Status, rep.Status == provider.CheckinClaimed, rep.Amount, rep.Msg)
	return rep, err
}

func asProviderError(err error, target **provider.Error) bool { return errors.As(err, target) }
