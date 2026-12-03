package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yreidev/upstream-ops/backend/notify"
)

func registerCallbacks(g *gin.RouterGroup, d *Deps) {
	g.POST("/callbacks/channel-sync", func(c *gin.Context) {
		handleChannelSyncCallback(c, d)
	})
}

func resolveCallbackSecret(d *Deps) string {
	if d.CallbackSecret != "" {
		return d.CallbackSecret
	}
	if d.Runtime != nil {
		return d.Runtime.SecuritySecret()
	}
	return ""
}

// handleChannelSyncCallback 处理 Server酱 Max ActionMotion sccall:// 发起的免登录签名重同步回调。
// 按 SCMax 协议规范返回 <= 100 字符纯文本，直接在手机 App 底部提示栏展示。
func handleChannelSyncCallback(c *gin.Context, d *Deps) {
	c.Header("Content-Type", "text/plain; charset=utf-8")

	cidRaw, err := strconv.ParseUint(c.Query("cid"), 10, 64)
	if err != nil || cidRaw == 0 {
		c.String(http.StatusBadRequest, "参数无效")
		return
	}
	expUnix, err := strconv.ParseInt(c.Query("exp"), 10, 64)
	if err != nil || expUnix <= 0 {
		c.String(http.StatusBadRequest, "参数无效")
		return
	}
	secret := resolveCallbackSecret(d)
	if err := notify.VerifyChannelSync(secret, uint(cidRaw), expUnix, c.Query("sig"), time.Now()); err != nil {
		if errors.Is(err, notify.ErrCallbackExpired) {
			c.String(http.StatusForbidden, "该操作链接已超过 72 小时有效期，请前往监控面板同步")
			return
		}
		c.String(http.StatusForbidden, "签名无效，拒绝执行")
		return
	}
	if d.Channels == nil || d.Jobs == nil || d.Monitor == nil {
		c.String(http.StatusServiceUnavailable, "同步服务暂不可用")
		return
	}
	ch, err := d.Channels.FindByID(uint(cidRaw))
	if err != nil {
		c.String(http.StatusNotFound, "未找到对应上游渠道")
		return
	}
	job, started, err := runChannelSync(d, ch)
	if err != nil {
		c.String(http.StatusServiceUnavailable, "启动同步失败："+truncatePlainText(err.Error(), 60))
		return
	}
	if !started {
		c.String(http.StatusOK, truncatePlainText(fmt.Sprintf("「%s」已在同步中（任务 #%d），请稍候", ch.Name, job.ID), 95))
		return
	}
	c.String(http.StatusOK, truncatePlainText(fmt.Sprintf("已启动「%s」后台同步任务（#%d）", ch.Name, job.ID), 95))
}

func truncatePlainText(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes-1]) + "…"
}
