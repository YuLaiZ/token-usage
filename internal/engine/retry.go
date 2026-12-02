package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/YuLaiZ/token-usage/internal/collector"
	"github.com/YuLaiZ/token-usage/internal/config"
	"github.com/YuLaiZ/token-usage/internal/db"
	"github.com/YuLaiZ/token-usage/internal/model"
	"github.com/YuLaiZ/token-usage/internal/ui"
)

// fullScanErrorSource 标记无日期采集失败需要按来源全量重试的客户端。
func fullScanErrorSource(source string) bool {
	return source == "antigravity" || source == "gemini"
}

func datedCollectErrorPrefix(source string) string {
	return source + " [date] "
}

// retryGroup 按 (date, source) 分组；需要全量补采时 date 为空。
type retryGroup struct {
	date   string
	source string
}

func groupByDateSource(errs []model.CollectionError) []retryGroup {
	fullSources := make(map[string]bool)
	for _, e := range errs {
		if fullScanErrorSource(e.Source) && strings.HasPrefix(e.Message, e.Source+" ") &&
			!strings.HasPrefix(e.Message, datedCollectErrorPrefix(e.Source)) {
			fullSources[e.Source] = true
		}
	}

	seen := make(map[retryGroup]bool)
	var groups []retryGroup
	for _, e := range errs {
		group := retryGroup{date: e.Date, source: e.Source}
		if fullSources[e.Source] {
			group.date = ""
		}
		if !seen[group] {
			seen[group] = true
			groups = append(groups, group)
		}
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].date == groups[j].date {
			return groups[i].source < groups[j].source
		}
		return groups[i].date < groups[j].date
	})
	return groups
}

// RunRetry 装配新依赖并执行重试
func RunRetry(cfg *config.Config, usageDB *db.DB, clientName string, log *slog.Logger, out io.Writer) error {
	return RunRetryWithDeps(NewDeps(cfg), usageDB, clientName, log, out)
}

// RunRetryWithDeps 接收已装配的依赖，便于测试注入 fixedCollector 覆盖成功/失败状态机。
func RunRetryWithDeps(deps *Deps, usageDB *db.DB, clientName string, log *slog.Logger, out io.Writer) error {
	return RunRetryWithDepsContext(context.Background(), deps, usageDB, clientName, log, out)
}

// RunRetryWithDepsContext 与 RunRetryWithDeps 相同，但沿用调用方 context，
// 使 CLI 取消能够中止 DB 更新和后续采集。
func RunRetryWithDepsContext(ctx context.Context, deps *Deps, usageDB *db.DB, clientName string, log *slog.Logger, out io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if deps == nil || deps.cfg == nil {
		return errors.New(ui.Bi("collect deps or config must not be empty", "采集依赖或配置不能为空"))
	}
	if usageDB == nil {
		return errors.New(ui.Bi("usage DB must not be empty", "usage DB 不能为空"))
	}
	if log == nil {
		log = slog.Default()
	}
	if clientName != "" && !hasCollector(deps, clientName) {
		return unknownClientError(clientName)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	errs, err := db.GetErrorsContext(ctx, usageDB, db.ErrorFilter{Source: clientName, Type: "error", Unresolved: true})
	if err != nil {
		return fmt.Errorf("%s: %w", ui.Bi("query failed records", "查询失败记录"), err)
	}
	if len(errs) == 0 {
		if out != nil {
			fmt.Fprintln(out, ui.Bi("no failed records to retry", "暂无需要重试的失败记录"))
		}
		return nil
	}

	groups := groupByDateSource(errs)
	if out != nil {
		fmt.Fprintf(out, "%s\n\n", ui.Bi(
			fmt.Sprintf("retrying %d failed collection groups...", len(groups)),
			fmt.Sprintf("重试 %d 组失败采集...", len(groups))))
	}
	retrySuccess := 0
	retryFailed := 0

	for _, group := range groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		fullScan := fullScanErrorSource(group.source) && group.date == ""
		dateLabel := group.date
		if fullScan {
			dateLabel = ui.Bi("all dates", "全部日期")
		}
		// 未知或禁用 collector 没有发生真实采集，不递增 retry_count。
		if !hasCollector(deps, group.source) || !collectorEnabled(deps, group.source) {
			if out != nil {
				fmt.Fprintf(out, "✗ %s (%s): %s\n", group.source, dateLabel,
					ui.Bi("source missing or disabled, retry skipped", "数据源不存在或未启用，未执行重试"))
			}
			retryFailed++
			continue
		}
		var updated int64
		retryReq := collector.CollectRequest{}
		if fullScan {
			updated, err = db.IncrementRetryCountBySource(ctx, usageDB, group.source)
		} else {
			retryReq.Dates = []string{group.date}
			updated, err = db.IncrementRetryCountByDateSource(ctx, usageDB, group.date, group.source)
		}
		if err != nil {
			log.Error("atomic retry count update failed", "client", group.source, "date", dateLabel, "error", err)
			retryFailed++
			continue
		}
		if updated == 0 {
			// 查询后到执行前记录已被其他成功采集解决；不再重复采集。
			if out != nil {
				fmt.Fprintf(out, "- %s (%s): %s\n", group.source, dateLabel,
					ui.Bi("error already resolved by another collection, skipping", "错误已被其他采集恢复，跳过"))
			}
			retrySuccess++
			continue
		}

		log.Info("retrying collection", "client", group.source, "date", dateLabel)
		// 失败时不新增错误；成功时 RunCollect 在写入事务内结案。
		result := RunCollect(ctx, deps, usageDB, log, nil, group.source, retryReq, false, false)
		if err := ctx.Err(); err != nil {
			return err
		}
		if result.Complete() {
			if out != nil {
				fmt.Fprintf(out, "✓ %s (%s): %s\n", group.source, dateLabel,
					ui.Bi("retry succeeded", "重试成功"))
			}
			retrySuccess++
		} else {
			reason := result.Err
			if reason == nil {
				reason = errors.New(ui.Bi("collection not fully executed", "采集未完整执行"))
			}
			if out != nil {
				fmt.Fprintf(out, "✗ %s (%s): %s: %v\n", group.source, dateLabel,
					ui.Bi("retry failed", "重试失败"), reason)
			}
			retryFailed++
		}
	}

	if out != nil {
		fmt.Fprintf(out, "\n%s\n", ui.Bi(
			fmt.Sprintf("retry done: %d succeeded, %d failed", retrySuccess, retryFailed),
			fmt.Sprintf("重试完成: %d 成功, %d 失败", retrySuccess, retryFailed)))
	}
	if retryFailed > 0 {
		return errors.New(ui.Bi(
			fmt.Sprintf("some retries failed: %d groups", retryFailed),
			fmt.Sprintf("部分重试失败: %d 组", retryFailed)))
	}
	return nil
}

// RunCollectWithRetry 对单次采集失败做指数退避重试（设计文档 8.6/9.2）。
// collectFn 通常是 RunCollect 的适配闭包；抽参数便于测试注入失败/成功状态机。
// maxRetries 为重试上限（不含首次）；backoff(retryAttempt) 返回第 retryAttempt 次重试前的等待（从 1 起）。
// ctx 取消时退避 sleep 立即被打断并返回。全失败时返回最后一次 Result。
func RunCollectWithRetry(ctx context.Context, collectFn func(context.Context) Result,
	maxRetries int, backoff func(retryAttempt int) time.Duration, log *slog.Logger) Result {
	if ctx == nil {
		ctx = context.Background()
	}
	if collectFn == nil {
		return Result{Err: errors.New(ui.Bi("collectFn must not be nil", "collectFn 不能为空"))}
	}
	if err := ctx.Err(); err != nil {
		return Result{Err: err}
	}
	if backoff == nil {
		backoff = func(int) time.Duration { return 0 }
	}
	res := collectFn(ctx)
	if res.Complete() {
		return res
	}
	for attempt := 1; attempt <= maxRetries; attempt++ {
		// ctx 取消时不继续重试
		if err := ctx.Err(); err != nil {
			res.Err = errors.Join(res.Err, err)
			return res
		}
		wait := backoff(attempt)
		select {
		case <-ctx.Done():
			res.Err = errors.Join(res.Err, ctx.Err())
			return res
		case <-time.After(wait):
		}
		if log != nil {
			log.Info("daemon retrying collection", "attempt", attempt, "last_error", res.Err)
		}
		res = collectFn(ctx)
		if res.Complete() {
			return res
		}
	}
	return res
}
