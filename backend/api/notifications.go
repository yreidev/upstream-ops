package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/yreidev/upstream-ops/backend/notify"
	"github.com/yreidev/upstream-ops/backend/storage"
)

type notifyChannelOutput struct {
	storage.NotificationChannel
	Tags []string `json:"tags,omitempty"`
}

func buildNotifyChannelOutput(d *Deps, ch storage.NotificationChannel) notifyChannelOutput {
	out := notifyChannelOutput{NotificationChannel: ch}
	if d.Cipher == nil || ch.ConfigCipher == "" || ch.Type != storage.NotifyServerChanMax {
		return out
	}
	if decrypted, err := d.Cipher.Decrypt(ch.ConfigCipher); err == nil {
		out.Tags = notify.ExtractServerChanMaxTags(decrypted)
	}
	return out
}

func registerNotifications(g *gin.RouterGroup, d *Deps) {
	gpc := g.Group("/notifications/channels")
	gpc.GET("", func(c *gin.Context) {
		list, err := d.Notifies.ListChannels()
		if err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		outputs := make([]notifyChannelOutput, 0, len(list))
		for _, ch := range list {
			outputs = append(outputs, buildNotifyChannelOutput(d, ch))
		}
		c.JSON(http.StatusOK, gin.H{"data": outputs})
	})
	gpc.POST("", func(c *gin.Context) { createNotifyChannel(c, d) })
	gpc.PUT("/:id", func(c *gin.Context) { updateNotifyChannel(c, d) })
	gpc.DELETE("/:id", func(c *gin.Context) {
		id, err := uintParam(c, "id")
		if err != nil {
			fail(c, http.StatusBadRequest, err)
			return
		}
		if err := d.Notifies.DeleteChannel(id); err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	gpc.POST("/:id/test", func(c *gin.Context) { testNotify(c, d) })

	g.GET("/notifications/logs", func(c *gin.Context) {
		page, pageSize, err := parsePageQuery(c)
		if err != nil {
			fail(c, http.StatusBadRequest, err)
			return
		}
		list, total, err := d.Notifies.ListLogsPage(page, pageSize)
		if err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		channels, err := d.Notifies.ListChannels()
		if err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		channelMeta := make(map[uint]gin.H, len(channels))
		for _, ch := range channels {
			channelMeta[ch.ID] = gin.H{
				"channel_name": ch.Name,
				"channel_type": ch.Type,
			}
		}
		items := make([]gin.H, 0, len(list))
		for _, item := range list {
			meta := channelMeta[item.ChannelID]
			row := gin.H{
				"id":                  item.ID,
				"channel_id":          item.ChannelID,
				"upstream_channel_id": item.UpstreamChannelID,
				"event":               item.Event,
				"subject":             item.Subject,
				"body":                item.Body,
				"success":             item.Success,
				"error_message":       item.ErrorMessage,
				"sent_at":             item.SentAt,
			}
			for k, v := range meta {
				row[k] = v
			}
			items = append(items, row)
		}
		pages := 1
		if total > 0 {
			pages = int((total + int64(pageSize) - 1) / int64(pageSize))
		}
		c.JSON(http.StatusOK, gin.H{"data": gin.H{
			"items":     items,
			"total":     total,
			"page":      page,
			"page_size": pageSize,
			"pages":     pages,
		}})
	})
}

type notifyChannelInput struct {
	Name          string                          `json:"name" binding:"required"`
	Type          storage.NotificationChannelType `json:"type" binding:"required"`
	Config        string                          `json:"config"` // JSON string；编辑时可留空保留原值
	Tags          *[]string                       `json:"tags"`   // 可选附加标签；编辑不改 SendKey 时也可单独更新
	Subscriptions string                          `json:"subscriptions"`
	Enabled       bool                            `json:"enabled"`
}

// normalizeSubscriptions 把输入的订阅 JSON 字符串规整为 "[]" 或合法订阅规则数组。
// 解析失败返回错误以便 API 返回 400。
func normalizeSubscriptions(raw string) (string, error) {
	if raw == "" || raw == "null" {
		return "[]", nil
	}
	var list []notify.Subscription
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return "", err
	}
	out, err := json.Marshal(list)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func createNotifyChannel(c *gin.Context, d *Deps) {
	var in notifyChannelInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if !notify.Supported(in.Type) {
		fail(c, http.StatusBadRequest, fmt.Errorf("unsupported notification channel type: %s", in.Type))
		return
	}
	if in.Config == "" {
		fail(c, http.StatusBadRequest, errors.New("config is required"))
		return
	}
	rawCfg := in.Config
	if in.Tags != nil {
		merged, err := notify.MergeServerChanMaxTags(rawCfg, *in.Tags)
		if err != nil {
			fail(c, http.StatusBadRequest, err)
			return
		}
		rawCfg = merged
	}
	if err := notify.ValidateConfig(in.Type, rawCfg); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	subs, err := normalizeSubscriptions(in.Subscriptions)
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	cipherCfg, err := d.Cipher.Encrypt(rawCfg)
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	ch := &storage.NotificationChannel{
		Name:          in.Name,
		Type:          in.Type,
		ConfigCipher:  cipherCfg,
		Subscriptions: subs,
		Enabled:       in.Enabled,
	}
	if err := d.Notifies.CreateChannel(ch); err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": buildNotifyChannelOutput(d, *ch)})
}

func updateNotifyChannel(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	ch, err := d.Notifies.FindChannel(id)
	if err != nil {
		fail(c, http.StatusNotFound, err)
		return
	}
	var in notifyChannelInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if !notify.Supported(in.Type) {
		fail(c, http.StatusBadRequest, fmt.Errorf("unsupported notification channel type: %s", in.Type))
		return
	}

	rawCfg := in.Config
	switch {
	case rawCfg != "" && in.Tags != nil:
		merged, mergeErr := notify.MergeServerChanMaxTags(rawCfg, *in.Tags)
		if mergeErr != nil {
			fail(c, http.StatusBadRequest, mergeErr)
			return
		}
		rawCfg = merged
	case rawCfg != "" && in.Tags == nil:
		// 单独通过 config 更新 SendKey 且未传 tags 字段时，若新 config 未带 tags 则保留原自定义标签
		if notify.ExtractServerChanMaxTags(rawCfg) == nil && d.Cipher != nil && ch.ConfigCipher != "" {
			if existingDecrypted, decErr := d.Cipher.Decrypt(ch.ConfigCipher); decErr == nil {
				if existingTags := notify.ExtractServerChanMaxTags(existingDecrypted); len(existingTags) > 0 {
					if merged, mergeErr := notify.MergeServerChanMaxTags(rawCfg, existingTags); mergeErr == nil {
						rawCfg = merged
					}
				}
			}
		}
	case rawCfg == "" && in.Tags != nil:
		if d.Cipher == nil {
			fail(c, http.StatusInternalServerError, errors.New("cipher is not configured"))
			return
		}
		existingDecrypted, decErr := d.Cipher.Decrypt(ch.ConfigCipher)
		if decErr != nil {
			fail(c, http.StatusInternalServerError, fmt.Errorf("decrypt config: %w", decErr))
			return
		}
		merged, mergeErr := notify.MergeServerChanMaxTags(existingDecrypted, *in.Tags)
		if mergeErr != nil {
			fail(c, http.StatusBadRequest, mergeErr)
			return
		}
		rawCfg = merged
	}

	if rawCfg != "" {
		if err := notify.ValidateConfig(in.Type, rawCfg); err != nil {
			fail(c, http.StatusBadRequest, err)
			return
		}
	}
	subs, err := normalizeSubscriptions(in.Subscriptions)
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	ch.Name = in.Name
	ch.Type = in.Type
	ch.Enabled = in.Enabled
	ch.Subscriptions = subs
	if rawCfg != "" {
		cipherCfg, err := d.Cipher.Encrypt(rawCfg)
		if err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		ch.ConfigCipher = cipherCfg
	}
	if err := d.Notifies.UpdateChannel(ch); err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": buildNotifyChannelOutput(d, *ch)})
}

func testNotify(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	ch, err := d.Notifies.FindChannel(id)
	if err != nil {
		fail(c, http.StatusNotFound, err)
		return
	}
	msg := notify.Message{
		Subject: "测试通知",
		Short:   "UpstreamOps 测试推送已连通",
		Body:    "这是一条来自 UpstreamOps 的测试消息。",
		Tags:    []string{"测试"},
	}
	if err := d.Dispatcher.Send(c.Request.Context(), ch, msg); err != nil {
		c.JSON(http.StatusOK, gin.H{"ok": false, "error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
