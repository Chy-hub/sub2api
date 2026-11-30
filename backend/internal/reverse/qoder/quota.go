package qoder

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/reverse"
)

type QuotaBucket struct {
	Used, Total, Remaining float64
	ResetTime              string
}
type Quota struct {
	Plan                          string
	UserQuota, AddonQuota, Shared *QuotaBucket
	IsQuotaExceeded               bool
	ExpiresAt                     int64
}

const sashUsagePath = "/sash/api/v2/me/usage"

func (p *Provider) Quota(ctx context.Context, acc *reverse.Account) (*reverse.QuotaFetchResponse, error) {
	br, err := p.bridgeFor(ctx, acc)
	if err != nil {
		return nil, err
	}
	token := br.session.Identity.SecurityOauthToken
	ep := endpointsFor(br.region)
	client := reverse.HTTPClient(acc.ProxyURL)
	userAgent := outboundUserAgent(acc)

	// Leave time for the legacy endpoint when the newer one is unavailable.
	sashCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	raw, sashErr := fetchQuotaJSON(sashCtx, client, ep.sashBase+sashUsagePath, token, userAgent)
	cancel()
	var quota Quota
	if usage, ok := raw["qoderUsage"].(map[string]any); sashErr == nil && ok {
		quota = readQuota(usage)
		quota.IsQuotaExceeded = quota.IsQuotaExceeded || raw["isQuotaExceeded"] == true
		if quota.ExpiresAt == 0 {
			quota.ExpiresAt = parseQuotaExpiresAt(raw["expiresAt"])
		}
	}
	if quota.UserQuota == nil && quota.AddonQuota == nil && quota.Shared == nil {
		// Organization-managed accounts can return only enterpriseUsage.
		legacy, err := fetchQuotaJSON(ctx, client, ep.quota, token, userAgent)
		if err != nil {
			return nil, err
		}
		quota = readQuota(legacy)
	}
	quota.Plan = fetchPlanName(ctx, client, ep.plan, token, userAgent)
	result := BuildQuotaResponse(&quota)
	return &result, nil
}

func fetchQuotaJSON(ctx context.Context, client *http.Client, endpoint, token, userAgent string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	// 与 cosy 签名接口共用同一份 UA：同一个账号在额度接口上报另一个客户端，
	// 与对话接口的画像就对不上了。
	setUserAgent(req, userAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := readBodyLimited(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, upstreamError(resp.StatusCode, resp.Header, body, token)
	}
	return decodeJSONResponse(body)
}

func readQuota(raw map[string]any) Quota {
	return Quota{
		UserQuota:       extractQuotaBucket(raw, "userQuota"),
		AddonQuota:      extractQuotaBucket(raw, "addOnQuota"),
		Shared:          extractSharedPackage(raw),
		IsQuotaExceeded: raw["isQuotaExceeded"] == true,
		ExpiresAt:       parseQuotaExpiresAt(raw["expiresAt"]),
	}
}

func extractQuotaBucket(data map[string]any, key string) *QuotaBucket {
	obj, okObj := data[key].(map[string]any)
	if !okObj {
		return nil
	}
	return bucketFromObject(obj)
}

// extractSharedPackage 读取「共享资源包」。
//
// 团队账号的主额度不在 userQuota（订阅席位）里：席位用尽后（3000/3000），
// 真正还能用的额度在顶层 orgResourcePackage 中。该桶的总额字段叫 cap 而不是
// total，另带 available 说明当前能否取用；available=false（过期 / 停用 / 已
// 退还）时余额取不出来，按「没有这份额度」处理，否则页面会展示一份无法使用
// 的数字。
func extractSharedPackage(data map[string]any) *QuotaBucket {
	obj, okObj := data["orgResourcePackage"].(map[string]any)
	if !okObj {
		return nil
	}
	if available, okAvailable := obj["available"].(bool); okAvailable && !available {
		return nil
	}
	return bucketFromObject(obj)
}

// bucketFromObject 把一个额度桶对象读成 QuotaBucket，保留上游明确返回的零值。
//
// 总额接受 total 与 cap 两种拼写：组织共享资源包用 cap，其余桶用 total。
func bucketFromObject(obj map[string]any) *QuotaBucket {
	total, hasTotal := quotaNumber(obj["total"])
	if !hasTotal {
		total, hasTotal = quotaNumber(obj["cap"])
	}
	used, hasUsed := quotaNumber(obj["used"])
	remaining, hasRemaining := quotaNumber(obj["remaining"])
	if !hasTotal && !hasUsed && !hasRemaining {
		return nil
	}
	if hasTotal && hasUsed && !hasRemaining {
		remaining = max(0, total-used)
	}
	if hasTotal && hasRemaining && !hasUsed {
		used = max(0, total-remaining)
	}
	bucket := &QuotaBucket{
		Used:      used,
		Total:     total,
		Remaining: remaining,
	}
	if reset, okReset := obj["resetTime"].(string); okReset {
		bucket.ResetTime = reset
	} else if reset, okReset := obj["reset_time"].(string); okReset {
		bucket.ResetTime = reset
	}
	return bucket
}

// BuildQuotaResponse 把上游额度翻译成宿主的归一化结构。
func BuildQuotaResponse(quota *Quota) reverse.QuotaFetchResponse {
	response := reverse.QuotaFetchResponse{}
	if quota.Plan != "" {
		response.Subscription = &reverse.QuotaSubscription{
			Plan: quota.Plan, TierName: quota.Plan, TierID: quota.Plan,
		}
	}
	// Summary 与 Groups 必须同序：页头数字取的是 Summary 里第一个有容量的族，
	// 两条路径各排各的就会出现「页头 2000/3000、第一条却写着 0/3000」这种
	// 自相矛盾的展示。
	//
	// 全 0 的桶既不进 Summary 也不进 Groups：Free 账号的「套餐额度 0/0」会在
	// 面板上占掉一整排 chip 加一条 0% 进度条，纯粹是噪音。但若**所有**桶都是
	// 空的（额度真用光了），至少保留一个，否则面板只会显示「暂无额度数据」，
	// 看不出「已经用完」。
	anyData := quotaBucketHasData(quota.UserQuota) || quotaBucketHasData(quota.AddonQuota) || quotaBucketHasData(quota.Shared)
	for _, family := range orderedQuotaFamilies(quota) {
		bucket := family.bucket
		// Keep a bucket when it holds data, or when every bucket is empty and
		// this is the first surviving one (so "used up" stays visible).
		if anyData {
			if !quotaBucketHasData(bucket) {
				continue
			}
		} else if len(response.Groups) > 0 {
			continue
		}
		if group := quotaGroup(family.group, bucket); group != nil {
			response.Groups = append(response.Groups, *group)
		}
		// total 必须一并输出：页面的「剩余/总额 + 使用率」要它才能算比例。
		// 上游对 Free 计划可能给 total=0（额度按剩余量计），此时仍输出 0——
		// 页面会显示 "—"，比编一个数诚实。
		response.Summary = append(response.Summary,
			reverse.QuotaMetric{Key: family.prefix + "_remaining", Label: family.label + "剩余额度", Value: bucket.Remaining, Unit: "credits"},
			reverse.QuotaMetric{Key: family.prefix + "_total", Label: family.label + "总额度", Value: bucket.Total, Unit: "credits"},
			reverse.QuotaMetric{Key: family.prefix + "_used", Label: family.label + "已用额度", Value: bucket.Used, Unit: "credits"})
	}
	if quota.IsQuotaExceeded {
		response.Summary = append(response.Summary,
			reverse.QuotaMetric{Key: "quota_exceeded", Label: "额度状态", Value: 1, Unit: "已用尽"})
	}
	if quota.ExpiresAt > 0 {
		expiresAt := quota.ExpiresAt
		// The quota endpoint may return milliseconds; the normalized "unix"
		// metric is seconds, matching the other account-management timestamps.
		if expiresAt >= 1e12 {
			expiresAt /= 1000
		}
		response.Summary = append(response.Summary,
			reverse.QuotaMetric{Key: "expires_at", Label: "额度到期时间", Value: float64(expiresAt), Format: "number", Unit: "unix"})
	}
	return response
}

// quotaFamily is one quota bucket together with its Summary key prefix and
// display names.
type quotaFamily struct {
	prefix string
	label  string
	group  string
	bucket *QuotaBucket
}

// orderedQuotaFamilies orders the buckets by "who still has quota".
//
// The account list shows the first family in Summary as the headline number,
// and "has capacity" includes "total>0, remaining==0" (quota legitimately used
// up). Qoder produces that state:
//
//	team account   plan 3000/3000 exhausted → add-on package expired
//	               (total=3000, remaining=0) → shared package 2000/3000
//	Free plan      plan 0/0 (upstream really says 0) → add-on 50/200
//
// A fixed order leaves the headline stuck on an exhausted bucket ("0 / 3000")
// while the account can still use 2000. So rank in three tiers: has remaining →
// has a total → everything else, keeping the natural
// plan → add-on → shared-package order within a tier.
func orderedQuotaFamilies(quota *Quota) []quotaFamily {
	all := []quotaFamily{
		{prefix: "user_quota", label: "套餐", group: "套餐额度", bucket: quota.UserQuota},
		{prefix: "addon_quota", label: "个人拓展包", group: "个人拓展包", bucket: quota.AddonQuota},
		{prefix: "shared_quota", label: "共享资源包", group: "共享资源包", bucket: quota.Shared},
	}
	ordered := make([]quotaFamily, 0, len(all))
	taken := make([]bool, len(all))
	appendMatching := func(keep func(quotaFamily) bool) {
		for index, family := range all {
			if taken[index] || family.bucket == nil || !keep(family) {
				continue
			}
			taken[index] = true
			ordered = append(ordered, family)
		}
	}
	appendMatching(func(family quotaFamily) bool { return family.bucket.Remaining > 0 })
	appendMatching(func(family quotaFamily) bool { return family.bucket.Total > 0 })
	appendMatching(func(quotaFamily) bool { return true })
	return ordered
}

// quotaBucketHasData reports whether a bucket carries any real number.
func quotaBucketHasData(bucket *QuotaBucket) bool {
	if bucket == nil {
		return false
	}
	return bucket.Total != 0 || bucket.Remaining != 0 || bucket.Used != 0
}

// quotaGroup 把额度桶转成「剩余比例」分组。
func quotaGroup(displayName string, bucket *QuotaBucket) *reverse.QuotaGroup {
	if bucket == nil {
		return nil
	}
	fraction := 0.0
	switch {
	case bucket.Total > 0:
		fraction = reverse.ClampFraction(bucket.Remaining / bucket.Total)
	case bucket.Remaining > 0:
		fraction = 1
	}
	description := fmt.Sprintf("已用 %.0f / 总计 %.0f，剩余 %.0f", bucket.Used, bucket.Total, bucket.Remaining)
	return &reverse.QuotaGroup{
		DisplayName: displayName,
		Buckets: []reverse.QuotaBucket{{
			Window:            "billing-cycle",
			RemainingFraction: fraction,
			ResetTime:         bucket.ResetTime,
			Description:       description,
		}},
	}
}

// parseQuotaExpiresAt accepts epoch seconds, numeric strings and RFC3339
// timestamps; otherwise a string-valued field silently became 0 and the expiry
// was omitted from the UI.
func parseQuotaExpiresAt(value any) int64 {
	switch typed := value.(type) {
	case float64:
		return int64(typed)
	case json.Number:
		parsed, _ := typed.Int64()
		return parsed
	case string:
		text := strings.TrimSpace(typed)
		if parsed, err := strconv.ParseInt(text, 10, 64); err == nil {
			return parsed
		}
		if at, err := time.Parse(time.RFC3339, text); err == nil {
			return at.Unix()
		}
	}
	return 0
}

func quotaNumber(value any) (float64, bool) {
	switch value := value.(type) {
	case float64:
		return value, true
	case int:
		return float64(value), true
	case int64:
		return float64(value), true
	case json.Number:
		parsed, err := value.Float64()
		return parsed, err == nil
	}
	return 0, false
}

// 签到状态取值。
