// Package redact 把错误信息里夹带的通知渠道密钥抹掉，再写日志或落库。
//
// 兼容历史通知记录（Telegram bot URL、?key= 参数）以及当前 Server酱 Max 的 scx- SendKey。
package redact

import "regexp"

const mask = "***"

var patterns = []*regexp.Regexp{
	// 历史迁移兼容：https://api.telegram.org/bot<token>/sendMessage、/file/bot<token>/...
	regexp.MustCompile(`(?i)(api\.telegram\.org/(?:file/)?bot)[^/\s"']+`),
	// 历史迁移与通用查询参数兼容：https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=<key>
	regexp.MustCompile(`(?i)([?&]key=)[^&\s"']+`),
	// Server酱 Max SendKey：scx-<uid>-<secret>
	regexp.MustCompile(`\b(scx-)[A-Za-z0-9]+-[A-Za-z0-9_-]+`),
}

// Secrets 返回抹掉已知密钥后的文本。
func Secrets(s string) string {
	for _, re := range patterns {
		s = re.ReplaceAllString(s, "${1}"+mask)
	}
	return s
}
