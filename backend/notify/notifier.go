// Package notify 通知发送统一接口与 Dispatcher。
//
// 支持 Server酱 Max（max.ft07.com），渠道凭据加密保存在 ConfigCipher 的 JSON 字段中。
package notify

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/yreidev/upstream-ops/backend/storage"
)

// Message 待发送的通知消息。
//
// ChannelID / ModelName 用于 Dispatcher 做订阅过滤：
//   - ChannelID = 来源上游 ID，0 表示系统消息或测试发送，跳过订阅过滤
//   - ModelName = 倍率相关事件填写当前分组名
type Message struct {
	Event     storage.NotificationEvent
	ChannelID uint
	ModelName string
	Subject   string
	Body      string
	Extra     map[string]any
}

// Notifier 通知渠道抽象。
type Notifier interface {
	Send(ctx context.Context, msg Message) error
	Type() storage.NotificationChannelType
}

// Factory 用解密后的 JSON 配置构造一个 Notifier。
type Factory func(rawConfig string) (Notifier, error)

var (
	mu       sync.RWMutex
	registry = map[storage.NotificationChannelType]Factory{}
)

// Register 由各 notifier 实现在 init() 中注册。
func Register(t storage.NotificationChannelType, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	registry[t] = f
}

// Supported 判断通知类型是否已注册。
func Supported(t storage.NotificationChannelType) bool {
	mu.RLock()
	defer mu.RUnlock()
	_, ok := registry[t]
	return ok
}

// ValidateConfig 校验指定通知渠道类型的配置 JSON 是否合法。
func ValidateConfig(t storage.NotificationChannelType, rawConfig string) error {
	mu.RLock()
	f, ok := registry[t]
	mu.RUnlock()
	if !ok {
		return fmt.Errorf("unknown notifier type: %s", t)
	}
	_, err := f(rawConfig)
	return err
}

// Build 根据存储模型 + 已解密配置构造 Notifier。
func Build(c *storage.NotificationChannel, decryptedConfig string) (Notifier, error) {
	if c == nil {
		return nil, errors.New("notification channel is nil")
	}
	mu.RLock()
	f, ok := registry[c.Type]
	mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown notifier type: %s", c.Type)
	}
	return f(decryptedConfig)
}

// sendTimeout 单次调用通知平台接口的超时。
const sendTimeout = 15 * time.Second

// SendError 是通知平台明确给出结果的发送失败，告诉 Dispatcher 要不要、隔多久重试。
type SendError struct {
	Err error
	// RetryAfter 平台要求的等待时间（如 Server酱 Max 429 rate_limited 的 retry_after）。
	RetryAfter time.Duration
	// Permanent 重试也不会成功：SendKey 无效/禁用、专属域名不匹配、参数错误、24 小时防火墙拦截等。
	Permanent bool
}

func (e *SendError) Error() string { return e.Err.Error() }
func (e *SendError) Unwrap() error { return e.Err }

// requestError 去掉 HTTP 客户端错误里的请求 URL（避免暴露专属入口地址或参数），只留底层原因。
func requestError(platform string, err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return fmt.Errorf("%s request: %w", platform, err)
}
