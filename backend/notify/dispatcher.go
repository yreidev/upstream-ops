package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/yreidev/upstream-ops/backend/crypto"
	"github.com/yreidev/upstream-ops/backend/redact"
	"github.com/yreidev/upstream-ops/backend/storage"
)

// Dispatcher 把单条事件 fan-out 到所有启用的通知渠道，并按 Policy 做去抖。
type Dispatcher struct {
	repo           *storage.Notifications
	cipher         *crypto.Cipher
	log            *slog.Logger
	mu             sync.RWMutex
	policy         Policy
	baseURL        string
	callbackSecret string
	cooldown       CooldownStore

	// failureMu 串行化失败计数的读改写（见 ReportFailure / ReportSuccess）。
	failureMu sync.Mutex
}

// NewDispatcher 用 *storage.Notifications 作为 CooldownStore 的具体实现，
// 跨重启的冷却记录持久化在 notification_cooldowns 表里。
//
// 如果上层需要注入 stub（比如单测），可以用 NewDispatcherWithCooldown。
func NewDispatcher(repo *storage.Notifications, cipher *crypto.Cipher, log *slog.Logger, policy Policy) *Dispatcher {
	return NewDispatcherWithCooldown(repo, cipher, log, policy, repo)
}

func NewDispatcherWithCooldown(repo *storage.Notifications, cipher *crypto.Cipher, log *slog.Logger, policy Policy, cooldown CooldownStore) *Dispatcher {
	if policy.SendMaxAttempts <= 0 {
		policy.SendMaxAttempts = 1
	}
	return &Dispatcher{
		repo:     repo,
		cipher:   cipher,
		log:      log,
		policy:   policy,
		cooldown: cooldown,
	}
}

// EnableActionCallbacks 启用公网面板链接与 ActionMotion sccall:// 签名回调按钮。
// UpdatePolicy 热重载不会清空这两个字段，确保设置页保存后交互按钮继续生效。
func (d *Dispatcher) EnableActionCallbacks(baseURL, secret string) {
	d.mu.Lock()
	d.baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	d.callbackSecret = secret
	d.mu.Unlock()
}

// UpdateBaseURL 更新公网面板根地址（若配置了非空值）。
func (d *Dispatcher) UpdateBaseURL(baseURL string) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return
	}
	d.mu.Lock()
	d.baseURL = trimmed
	d.mu.Unlock()
}

// Policy 返回当前策略，便于调用方做条件分支（如是否走批量路径）。
func (d *Dispatcher) Policy() Policy {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.policy
}

func (d *Dispatcher) UpdatePolicy(policy Policy) {
	if policy.SendMaxAttempts <= 0 {
		policy.SendMaxAttempts = 1
	}
	d.mu.Lock()
	d.policy = policy
	d.mu.Unlock()
}

// Send 把消息发送到一个具体的渠道（用于"测试发送"按钮）。
// 不走 Policy 过滤 / 不走重试——测试场景要求快速反馈，失败立刻显示出来。
func (d *Dispatcher) Send(ctx context.Context, ch *storage.NotificationChannel, msg Message) error {
	msg = d.withNotificationPrefix(msg)
	enriched := d.withRichActions(msg)
	cfgJSON, err := d.cipher.Decrypt(ch.ConfigCipher)
	if err != nil {
		return fmt.Errorf("decrypt config: %w", err)
	}
	n, err := Build(ch, cfgJSON)
	if err != nil {
		return err
	}
	err = n.Send(ctx, enriched)
	d.logResult(ch.ID, msg, err)
	return err
}

// Dispatch 按事件类型广播到所有启用的通知渠道，返回累计错误（部分失败也会写日志）。
//
// 订阅过滤：渠道配置 Subscriptions 非空时，必须有任意一条订阅命中 msg 才发送；
// 空订阅列表（""/null/[]）视为"订阅一切"，向后兼容已有通知渠道。
//
// 去抖：balance_low 同渠道在 BalanceLowCooldown 内不重复推送，状态在数据库里持久化。
// 失败：按 SendMaxAttempts 进行指数退避重试。
func (d *Dispatcher) Dispatch(ctx context.Context, msg Message) error {
	if d.suppress(msg) {
		return nil
	}
	return d.fanout(ctx, msg, nil)
}

// DispatchRateNotificationBatch 将一轮全渠道扫描的变化按通知渠道订阅过滤后，各发送一条汇总消息。
func (d *Dispatcher) DispatchRateNotificationBatch(ctx context.Context, batch RateNotificationBatch) error {
	if batch.Empty() {
		return nil
	}
	channels, err := d.repo.ListEnabledChannels()
	if err != nil || len(channels) == 0 {
		return err
	}
	var errs []error
	for i := range channels {
		ch := channels[i]
		subs, _ := ParseSubscriptions(ch.Subscriptions)
		filtered := filterRateNotificationBatch(batch, subs, d.Policy().MinChangePct)
		if filtered.Empty() {
			continue
		}
		if err := d.sendOne(ctx, &ch, BuildRateNotificationBatchMessage(filtered)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func filterRateNotificationBatch(batch RateNotificationBatch, subs []Subscription, minChangePct float64) RateNotificationBatch {
	filter := func(items []ChannelRateChange, event storage.NotificationEvent, applyThreshold bool) []ChannelRateChange {
		out := make([]ChannelRateChange, 0, len(items))
		for _, item := range items {
			if applyThreshold && !item.Change.ChangePctAbove(minChangePct) {
				continue
			}
			if len(subs) > 0 && !matchesRateBatchSubscription(subs, event, item) {
				continue
			}
			out = append(out, item)
		}
		return out
	}
	return RateNotificationBatch{
		Changed: filter(batch.Changed, storage.EventRateChanged, true),
		Added:   filter(batch.Added, storage.EventRateAdded, false),
		Removed: filter(batch.Removed, storage.EventRateRemoved, false),
	}
}

func matchesRateBatchSubscription(subs []Subscription, event storage.NotificationEvent, item ChannelRateChange) bool {
	msg := Message{Event: event, ChannelID: item.ChannelID, ModelName: item.Change.GroupName}
	if AnyMatch(subs, msg) {
		return true
	}
	if event == storage.EventRateAdded || event == storage.EventRateRemoved {
		msg.Event = storage.EventRateStructureChanged
		return AnyMatch(subs, msg)
	}
	return false
}

// suppress 判断是否要按 cooldown 跳过本次发送。
func (d *Dispatcher) suppress(msg Message) bool {
	policy := d.Policy()
	if msg.ChannelID == 0 {
		return false
	}

	cooldown := time.Duration(0)
	switch msg.Event {
	case storage.EventBalanceLow:
		cooldown = policy.BalanceLowCooldown
	default:
		return false
	}
	if cooldown <= 0 {
		return false
	}
	ok, err := d.cooldown.TryClaimCooldown(msg.ChannelID, msg.Event, cooldown)
	if err != nil {
		if d.log != nil {
			d.log.Warn("cooldown lookup failed, sending anyway",
				"err", err, "channel_id", msg.ChannelID, "event", msg.Event)
		}
		return false
	}
	if !ok && d.log != nil {
		d.log.Debug("notification suppressed by cooldown",
			"event", msg.Event,
			"channel_id", msg.ChannelID,
			"cooldown", cooldown,
		)
	}
	return !ok
}

// fanout 广播给所有启用的通知渠道（仅给 Dispatch 用；全渠道倍率通知自行完成订阅筛选）。
func (d *Dispatcher) fanout(ctx context.Context, msg Message, extraFilter func(*storage.NotificationChannel) bool) error {
	channels, err := d.repo.ListEnabledChannels()
	if err != nil {
		return err
	}
	if len(channels) == 0 {
		return nil
	}
	var errs []error
	for i := range channels {
		ch := channels[i]
		subs, _ := ParseSubscriptions(ch.Subscriptions)
		if len(subs) > 0 && !AnyMatch(subs, msg) {
			continue
		}
		if extraFilter != nil && !extraFilter(&ch) {
			continue
		}
		if err := d.sendOne(ctx, &ch, msg); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// sendOne 给单个通知渠道发送一条消息，包含"解密配置 → 构造 Notifier → 重试发送 → 写日志"。
func (d *Dispatcher) sendOne(ctx context.Context, ch *storage.NotificationChannel, msg Message) error {
	msg = d.withNotificationPrefix(msg)
	enriched := d.withRichActions(msg)
	cfgJSON, err := d.cipher.Decrypt(ch.ConfigCipher)
	if err != nil {
		d.logResult(ch.ID, msg, err)
		return fmt.Errorf("decrypt %s: %w", ch.Name, err)
	}
	n, err := Build(ch, cfgJSON)
	if err != nil {
		d.logResult(ch.ID, msg, err)
		return fmt.Errorf("build %s: %w", ch.Name, err)
	}
	sendErr := d.sendWithRetry(ctx, ch.Name, n, enriched)
	d.logResult(ch.ID, msg, sendErr)
	if sendErr != nil {
		return fmt.Errorf("send via %s: %w", ch.Name, sendErr)
	}
	return nil
}

func (d *Dispatcher) withNotificationPrefix(msg Message) Message {
	prefix := d.Policy().NotificationPrefix
	if prefix == "" || msg.Subject == "" {
		return msg
	}
	msg.Subject = prefix + msg.Subject
	return msg
}

// withRichActions 在发往外部平台前按事件补充公网面板链接、上游站点链接及 ActionMotion 重同步按钮；
// 不修改入库的 NotificationLog.Body，保持面板内历史记录清爽。
func (d *Dispatcher) withRichActions(msg Message) Message {
	d.mu.RLock()
	baseURL := d.baseURL
	secret := d.callbackSecret
	d.mu.RUnlock()

	links := make([]MessageLink, 0, len(msg.Links)+2)
	links = append(links, msg.Links...)

	if _, ok := IsPublicHTTPSURL(baseURL); ok {
		panelPath, panelLabel := panelLinkForEvent(msg.Event)
		links = append(links, MessageLink{
			Label: panelLabel,
			URL:   baseURL + panelPath,
		})
	}
	if _, ok := IsPublicHTTPSURL(msg.SiteURL); ok {
		links = append(links, MessageLink{
			Label: "前往上游站点",
			URL:   strings.TrimSpace(msg.SiteURL),
		})
	}
	msg.Links = links

	if msg.ActionButton == nil && msg.ChannelID > 0 && shouldAttachSyncButton(msg.Event) {
		msg.ActionButton = BuildChannelSyncActionButton(baseURL, secret, msg.ChannelID, msg.ChannelName, time.Now())
	}
	return msg
}

func panelLinkForEvent(ev storage.NotificationEvent) (path, label string) {
	switch ev {
	case storage.EventRateChanged, storage.EventRateStructureChanged, storage.EventRateAdded, storage.EventRateRemoved:
		return "/rates", "查看倍率变化"
	case storage.EventAnnouncement:
		return "/announcements", "查看上游公告"
	case "":
		return "/notifications", "打开监控面板"
	default:
		return "/channels", "打开监控面板"
	}
}

func shouldAttachSyncButton(ev storage.NotificationEvent) bool {
	switch ev {
	case storage.EventBalanceLow, storage.EventLoginFailed, storage.EventCaptchaFailed, storage.EventMonitorFailed:
		return true
	default:
		return false
	}
}

// sendWithRetry 指数退避重试发送。
//
// 重试策略：
//   - 最多 SendMaxAttempts 次（含首发）
//   - 退避 = 2^(attempt-1) * 1s，上限 30s（即 1s / 2s / 4s / 8s / 16s / 30s ...）
//   - 平台明确要求等待（SendError.RetryAfter，如 Server酱 Max 429 rate_limited）时按它等；超过 maxRetryAfter 就不再重试
//   - 平台明确拒绝（SendError.Permanent，如 SendKey 无效/停用、域名不匹配或 24h 防火墙拦截）时不重试
//   - ctx 被取消时立即返回，不再等待
func (d *Dispatcher) sendWithRetry(ctx context.Context, channelName string, n Notifier, msg Message) error {
	maxAttempts := d.Policy().SendMaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := n.Send(ctx, msg)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt == maxAttempts {
			break
		}
		delay := backoffDelay(attempt)
		var sendErr *SendError
		if errors.As(err, &sendErr) {
			if sendErr.Permanent || sendErr.RetryAfter > maxRetryAfter {
				break
			}
			if sendErr.RetryAfter > delay {
				delay = sendErr.RetryAfter
			}
		}
		if d.log != nil {
			d.log.Warn("notify send failed, will retry",
				"channel", channelName,
				"attempt", attempt,
				"max_attempts", maxAttempts,
				"retry_in", delay,
				"err", redact.Secrets(err.Error()),
			)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return lastErr
}

// maxRetryAfter 平台要求等待超过这个时间就放弃本条，不让一次扫描卡太久。
const maxRetryAfter = time.Minute

// backoffDelay 指数退避：第 1 次重试等 1s，第 2 次等 2s，第 3 次等 4s …
// 上限 30s 避免重试链拉得过长。
func backoffDelay(attempt int) time.Duration {
	const maxDelay = 30 * time.Second
	delay := time.Duration(1<<uint(attempt-1)) * time.Second
	if delay > maxDelay || delay <= 0 {
		return maxDelay
	}
	return delay
}

func (d *Dispatcher) logResult(channelID uint, msg Message, sendErr error) {
	log := &storage.NotificationLog{
		ChannelID:         channelID,
		UpstreamChannelID: msg.ChannelID,
		Event:             msg.Event,
		Subject:           msg.Subject,
		Body:              msg.Body,
		Success:           sendErr == nil,
	}
	if sendErr != nil {
		log.ErrorMessage = redact.Secrets(sendErr.Error())
	}
	if err := d.repo.AppendLog(log); err != nil && d.log != nil {
		d.log.Warn("append notification log", "err", err)
	}
}
