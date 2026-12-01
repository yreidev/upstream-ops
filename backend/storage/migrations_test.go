package storage

import (
	"encoding/json"
	"testing"
	"time"
)

func TestMigrateNotificationSubscriptions(t *testing.T) {
	db := openTestDB(t)
	// openTestDB 已经跑过一次迁移；清掉标记，模拟从旧版本升级。
	if err := db.Where("1 = 1").Delete(&AppliedMigration{}).Error; err != nil {
		t.Fatalf("reset migrations: %v", err)
	}

	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	var upstreamIDs []uint
	for i, created := range []time.Time{base, base.Add(time.Hour), base.Add(48 * time.Hour)} {
		ch := &Channel{Name: string(rune('a' + i)), Type: ChannelTypeNewAPI, SiteURL: "https://x.example", PasswordCipher: "x"}
		if err := db.Create(ch).Error; err != nil {
			t.Fatalf("create channel: %v", err)
		}
		if err := db.Model(&Channel{}).Where("id = ?", ch.ID).UpdateColumn("created_at", created).Error; err != nil {
			t.Fatalf("set created_at: %v", err)
		}
		upstreamIDs = append(upstreamIDs, ch.ID)
	}
	first, second := upstreamIDs[0], upstreamIDs[1]
	savedAt := base.Add(24 * time.Hour) // 第三个上游是通知渠道保存之后才加的

	subs := func(v any) string {
		raw, _ := json.Marshal(v)
		return string(raw)
	}
	fixtures := []NotificationChannel{
		{Name: "covers-all", Type: NotifyServerChanMax, ConfigCipher: "x", Enabled: true, Subscriptions: subs([]map[string]any{{
			"channel_ids": []uint{second, first},
			"mode":        "all",
			"events":      []string{"balance_low", "captcha_failed", "subscription_expiring", "login_failed"},
		}})},
		{Name: "partial", Type: NotifyServerChanMax, ConfigCipher: "x", Enabled: true, Subscriptions: subs([]map[string]any{{
			"channel_ids": []uint{first},
			"mode":        "all",
		}})},
		{Name: "groups", Type: NotifyServerChanMax, ConfigCipher: "x", Enabled: true, Subscriptions: subs([]map[string]any{{
			"channel_ids": []uint{first, second},
			"mode":        "groups",
			"groups":      []string{"default"},
			"events":      []string{"rate_changed"},
		}})},
		{Name: "empty", Type: NotifyServerChanMax, ConfigCipher: "x", Enabled: true, Subscriptions: "[]"},
		{Name: "broken", Type: NotifyServerChanMax, ConfigCipher: "x", Enabled: true, Subscriptions: "not json"},
	}
	for i := range fixtures {
		if err := db.Create(&fixtures[i]).Error; err != nil {
			t.Fatalf("create %s: %v", fixtures[i].Name, err)
		}
		if err := db.Model(&NotificationChannel{}).Where("id = ?", fixtures[i].ID).UpdateColumn("updated_at", savedAt).Error; err != nil {
			t.Fatalf("set updated_at: %v", err)
		}
	}

	if err := runDataMigrations(db); err != nil {
		t.Fatalf("run migrations: %v", err)
	}

	load := func(name string) (NotificationChannel, []map[string]any) {
		t.Helper()
		var nc NotificationChannel
		if err := db.Where("name = ?", name).Take(&nc).Error; err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		var out []map[string]any
		_ = json.Unmarshal([]byte(nc.Subscriptions), &out)
		return nc, out
	}

	nc, got := load("covers-all")
	if got[0]["all_channels"] != true {
		t.Fatalf("covers-all: all_channels = %v, want true (%s)", got[0]["all_channels"], nc.Subscriptions)
	}
	if ids := got[0]["channel_ids"].([]any); len(ids) != 2 {
		t.Fatalf("covers-all: channel_ids must be kept for rollback, got %v", ids)
	}
	wantEvents := []any{"balance_low", "captcha_failed", "login_failed", "monitor_failed", "recovered"}
	if events := got[0]["events"].([]any); !equalAny(events, wantEvents) {
		t.Fatalf("covers-all: events = %v, want %v", events, wantEvents)
	}
	if !nc.UpdatedAt.Equal(savedAt) {
		t.Fatalf("covers-all: updated_at changed to %s", nc.UpdatedAt)
	}

	if _, got := load("partial"); got[0]["all_channels"] != nil || got[0]["events"] != nil {
		t.Fatalf("partial subscription must stay untouched: %v", got)
	}
	if _, got := load("groups"); got[0]["all_channels"] != nil {
		t.Fatalf("groups-mode subscription must not become all_channels: %v", got)
	} else if events := got[0]["events"].([]any); !equalAny(events, []any{"rate_changed", "login_failed", "monitor_failed", "recovered"}) {
		t.Fatalf("groups: events = %v", events)
	}
	if nc, _ := load("empty"); nc.Subscriptions != "[]" {
		t.Fatalf("empty subscriptions changed: %s", nc.Subscriptions)
	}
	if nc, _ := load("broken"); nc.Subscriptions != "not json" {
		t.Fatalf("broken subscriptions changed: %s", nc.Subscriptions)
	}

	// 标记写入后再跑不会重复执行：手工改回去的规则保持原样。
	if err := db.Model(&NotificationChannel{}).Where("name = ?", "partial").
		UpdateColumn("subscriptions", subs([]map[string]any{{"channel_ids": []uint{first, second}, "mode": "all"}})).Error; err != nil {
		t.Fatalf("edit partial: %v", err)
	}
	if err := runDataMigrations(db); err != nil {
		t.Fatalf("rerun migrations: %v", err)
	}
	if _, got := load("partial"); got[0]["all_channels"] != nil {
		t.Fatalf("migration ran twice: %v", got)
	}
}

func TestRedactNotificationLogSecretsMigration(t *testing.T) {
	db := openTestDB(t)
	if err := db.Where("1 = 1").Delete(&AppliedMigration{}).Error; err != nil {
		t.Fatalf("reset migrations: %v", err)
	}
	now := time.Now()
	logs := []NotificationLog{
		{ChannelID: 1, Event: EventBalanceLow, Subject: "a", SentAt: now,
			ErrorMessage: `Post "https://api.telegram.org/bot123:ABC-def/sendMessage": context deadline exceeded`},
		{ChannelID: 2, Event: EventBalanceLow, Subject: "b", SentAt: now,
			ErrorMessage: `Post "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc-123": i/o timeout`},
		{ChannelID: 1, Event: EventBalanceLow, Subject: "c", SentAt: now, ErrorMessage: "telegram returned 429 Too Many Requests"},
	}
	for i := range logs {
		if err := db.Create(&logs[i]).Error; err != nil {
			t.Fatalf("create log: %v", err)
		}
	}
	if err := runDataMigrations(db); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	want := []string{
		`Post "https://api.telegram.org/bot***/sendMessage": context deadline exceeded`,
		`Post "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=***": i/o timeout`,
		"telegram returned 429 Too Many Requests",
	}
	for i := range logs {
		var got NotificationLog
		if err := db.Take(&got, logs[i].ID).Error; err != nil {
			t.Fatalf("load log: %v", err)
		}
		if got.ErrorMessage != want[i] {
			t.Errorf("log %d = %q, want %q", i, got.ErrorMessage, want[i])
		}
	}
}

func TestNotificationFailureStates(t *testing.T) {
	repo := NewNotifications(openTestDB(t))
	t0 := time.Date(2026, 10, 13, 1, 0, 0, 0, time.UTC)

	st, err := repo.RecordFailure(7, "login", "first", t0)
	if err != nil || st.Failures != 1 || !st.FirstFailedAt.Equal(t0) {
		t.Fatalf("first failure = %+v, %v", st, err)
	}
	st, err = repo.RecordFailure(7, "login", "second", t0.Add(15*time.Minute))
	if err != nil || st.Failures != 2 || !st.FirstFailedAt.Equal(t0) || st.LastError != "second" {
		t.Fatalf("second failure = %+v, %v", st, err)
	}
	if err := repo.MarkFailureNotified(7, "login", t0.Add(15*time.Minute)); err != nil {
		t.Fatalf("mark notified: %v", err)
	}
	if _, err := repo.RecordFailure(7, "rates", "x", t0); err != nil {
		t.Fatalf("record rates: %v", err)
	}

	cleared, err := repo.ClearFailures(7, []string{"login", "captcha"})
	if err != nil || len(cleared) != 1 || cleared[0].Kind != "login" || cleared[0].NotifiedAt == nil || cleared[0].Failures != 2 {
		t.Fatalf("clear = %+v, %v", cleared, err)
	}
	if cleared, err := repo.ClearFailures(7, []string{"login"}); err != nil || len(cleared) != 0 {
		t.Fatalf("second clear = %+v, %v", cleared, err)
	}
	if st, err := repo.RecordFailure(7, "rates", "y", t0.Add(time.Minute)); err != nil || st.Failures != 2 {
		t.Fatalf("other kind must be untouched: %+v, %v", st, err)
	}
}

func equalAny(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRemoveCCHAndDegradeDataMigration(t *testing.T) {
	db := openTestDB(t)
	now := time.Now()
	fixtures := []NotificationChannel{
		{Name: "mixed", Type: NotifyServerChanMax, ConfigCipher: "x", Enabled: true,
			Subscriptions: `[{"channel_ids":[1],"mode":"all","events":["rate_changed","cch_sync","degrade","recovered"]},{"channel_ids":[2],"mode":"all","events":["degrade"]},{"channel_ids":[3],"mode":"all"}]`},
		{Name: "only-removed", Type: NotifyServerChanMax, ConfigCipher: "x", Enabled: true,
			Subscriptions: `[{"channel_ids":[1],"mode":"all","events":["cch_sync","degrade"]}]`},
		{Name: "everything", Type: NotifyServerChanMax, ConfigCipher: "x", Enabled: true, Subscriptions: "[]"},
		{Name: "broken", Type: NotifyServerChanMax, ConfigCipher: "x", Enabled: true, Subscriptions: "not json"},
	}
	for i := range fixtures {
		if err := db.Create(&fixtures[i]).Error; err != nil {
			t.Fatalf("create %s: %v", fixtures[i].Name, err)
		}
	}
	for _, st := range []NotificationFailureState{
		{ChannelID: 0, Kind: "cch_sync", Failures: 1, FirstFailedAt: now, LastFailedAt: now},
		{ChannelID: 1, Kind: "rates", Failures: 1, FirstFailedAt: now, LastFailedAt: now},
	} {
		if err := db.Create(&st).Error; err != nil {
			t.Fatalf("create failure state %s: %v", st.Kind, err)
		}
	}
	for _, j := range []BackgroundJob{
		{Kind: JobKind("cch_sync"), Source: JobScheduled, Title: "cch", Status: JobSucceeded, StartedAt: now},
		{Kind: JobKind("degrade_check"), Source: JobManual, Title: "d1", Status: JobSucceeded, StartedAt: now},
		{Kind: JobKind("degrade_check_all"), Source: JobScheduled, Title: "d2", Status: JobSucceeded, StartedAt: now},
		{Kind: JobBalanceScan, Source: JobScheduled, Title: "bal", Status: JobSucceeded, StartedAt: now},
	} {
		if err := db.Create(&j).Error; err != nil {
			t.Fatalf("create job %s: %v", j.Kind, err)
		}
	}
	for _, ml := range []MonitorLog{
		{ChannelID: 0, Job: MonitorJob("cch_sync"), Success: true, StartedAt: now, FinishedAt: now},
		{ChannelID: 1, Job: MonitorJobRates, Success: true, StartedAt: now, FinishedAt: now},
	} {
		if err := db.Create(&ml).Error; err != nil {
			t.Fatalf("create monitor log %s: %v", ml.Job, err)
		}
	}

	if err := removeCCHAndDegradeData(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	var rows []NotificationChannel
	if err := db.Order("id").Find(&rows).Error; err != nil {
		t.Fatalf("load channels: %v", err)
	}
	got := map[string]NotificationChannel{}
	for _, r := range rows {
		got[r.Name] = r
	}
	if want := `[{"channel_ids":[1],"events":["rate_changed","recovered"],"mode":"all"},{"channel_ids":[3],"mode":"all"}]`; got["mixed"].Subscriptions != want || !got["mixed"].Enabled {
		t.Fatalf("mixed = enabled:%v subs:%s, want %s", got["mixed"].Enabled, got["mixed"].Subscriptions, want)
	}
	if got["only-removed"].Subscriptions != "[]" || got["only-removed"].Enabled {
		t.Fatalf("only-removed must be disabled with empty subs, got enabled:%v subs:%s", got["only-removed"].Enabled, got["only-removed"].Subscriptions)
	}
	if got["everything"].Subscriptions != "[]" || !got["everything"].Enabled {
		t.Fatalf("everything changed: %+v", got["everything"])
	}
	if got["broken"].Subscriptions != "not json" || !got["broken"].Enabled {
		t.Fatalf("broken changed: %+v", got["broken"])
	}

	var failCount, jobCount, logCount int64
	db.Model(&NotificationFailureState{}).Count(&failCount)
	db.Model(&BackgroundJob{}).Count(&jobCount)
	db.Model(&MonitorLog{}).Count(&logCount)
	if failCount != 1 || jobCount != 1 || logCount != 1 {
		t.Fatalf("remaining rows = fail:%d job:%d log:%d, want 1/1/1", failCount, jobCount, logCount)
	}
}
