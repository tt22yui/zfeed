// Package syncjob 是抓取流水线的调度层（PLAN §5）。
//
// 它把「什么时候抓、抓完怎么记账」从 HTTP 层剥出来，供两个入口共用：
// 后台调度循环（Runner.Run）与用户手动触发的刷新接口。
//
// 包名不叫 sync 是刻意的：sync 是标准库，同名会让所有引用处都要起别名。
//
// 三条硬约束（AGENTS.md #5）：
//  1. 单源失败不许拖垮 worker —— 每次抓取都有独立的超时上下文；
//  2. 同域最多 1 并发 —— 用按 domain 的容量 1 信号量限速，避免被站点封；
//  3. 连续失败走指数退避 —— 5m / 10m / 30m / 2h 封顶。
package syncjob

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tt22yui/zfeed/internal/feed"
	"github.com/tt22yui/zfeed/internal/ingest"
	"github.com/tt22yui/zfeed/internal/store"
)

const (
	// DefaultWorkers 是全局并发抓取上限（PLAN §5「全局 worker 池（默认 4）」）。
	DefaultWorkers = 4

	// DefaultTick 是调度扫描周期。一分钟一次足够：源的刷新间隔最小是 10 分钟，
	// 再密也只是空转。
	DefaultTick = 60 * time.Second

	// syncTimeout 是单源一次抓取（含等锁）的上限。
	//
	// feed.Client 自带 10s 请求超时，这里给 30s 是给「等锁 + 解析 + 归一化 + 入库 +
	// 裁旧」留余量：大源的 XML 解析和 500 行批删都要时间，卡在 10s 会把已经下载到的
	// 内容丢掉。外层不动 10s，网络请求本身仍然卡在 10s 内。
	//
	// 不变式：syncTimeout > domainWaitTimeout + feed 层的 10s 超时。
	// 违反它会让 domainWaitTimeout 的 timer 永远不可达（第 3 步回归抓到过一次：
	// 15s 的 syncTimeout 先把 worker 的 ctx 耗掉，等锁超时被误判成「进程正在关闭」
	// 而静默丢弃）。TestTimeoutInvariant 会盯着这条。
	syncTimeout = 30 * time.Second

	// domainWaitTimeout 是等待同域信号量的上限。
	//
	// 不能无限等：一个响应很慢的同域源会把整个 worker 池慢慢耗光，最后表现为
	// 「调度器活着但什么都不抓」。等不到不算失败——同域拥塞是调度现象、不是源故障，
	// 计进 error_count 会把健康源推进 2 小时退避——只把这次抓取延后一分钟重排。
	domainWaitTimeout = 15 * time.Second

	// deferDelay 是同域繁忙时把该源重排的延迟。
	//
	// 一分钟足够让占着信号量的那次抓取结束（单次抓取上限 30s），又远小于最短的
	// 刷新间隔（10 分钟），不会造成实质性的重复抓取。
	deferDelay = time.Minute

	// dueLimit 是单轮调度最多取的源数，与队列容量一致。
	// 直接引用 store 的默认值，避免两处各写一个 200 而漂移。
	dueLimit = store.DefaultDueLimit

	// queueCap 是待抓队列容量。满了就跳过本轮剩余，不阻塞 tick。
	queueCap = dueLimit

	// maxErrLen 是 feeds.last_error 的长度上限。
	maxErrLen = 300

	// filterLogSamples / filterLogTitleBytes 控制「按关键字过滤」那条日志的体量：
	// 最多记 3 条样本、标题截到 40 字节（truncate 会在 rune 边界收口），
	// 够定位「关键字设太宽」又不至于刷屏。
	filterLogSamples    = 3
	filterLogTitleBytes = 40
)

// backoff 是连续失败后的等待时间（PLAN §2 #4：5m → 10m → 30m → 2h 封顶）。
//
// 取值与 error_count 对应：第 1 次失败等 5m，第 2 次 10m，第 3 次 30m，
// 第 4 次及以后 2h。
//
// 但真正生效的是 max(间隔, backoff)，而间隔已经档位化（最小 10 分钟），
// 所以首档 5m 与次档 10m 都被间隔完全遮住：errCount=1 与 2 实际都落在 10m，
// 能看出差别的只剩 30m 与 2h 两档（实测见 TestNextFailureTable 的 10/10/30/120）。
// 表本身刻意不改：动首档会连带改掉 errCount=2 的行为（10m→30m），
// 那是为一个已不可达的路径新增状态，收益为零。
var backoff = []time.Duration{
	5 * time.Minute,
	10 * time.Minute,
	30 * time.Minute,
	2 * time.Hour,
}

// ErrDomainBusy 表示同域信号量在 domainWaitTimeout 内没等到。
//
// 单独一个哨兵而不是复用 ctx 的错误：这两件事的处置完全相反——
// 等锁超时是「延后」，父 ctx 取消是「静默丢弃、不写库」。混在一起会让前者
// 被当成进程关闭而白等一轮（第 3 步回归抓到的缺陷）。
var ErrDomainBusy = errors.New("同域抓取繁忙")

// Runner 执行抓取并维护调度状态。所有方法都可并发调用。
type Runner struct {
	store *store.Store
	feeds *feed.Client
	log   *slog.Logger

	// workers 是 worker 池大小，默认 DefaultWorkers。
	workers int

	// domainSem 是同域信号量：key 是小写 hostname，value 容量 1 的 channel。
	//
	// 用 channel 而不是 sync.Mutex，是因为需要「最多等 N 秒」这种带超时的获取；
	// select + time.After 只有 channel 能做到，Mutex 只能死等。
	domainSem map[string]chan struct{}

	// inflight 记录正在抓取中的源 id，用于投递侧去重。
	//
	// 没有它的话，上一轮抓取还没写回 next_fetch_at 时，下一轮 tick 会把同一个源
	// 再次排队（QA 实测 20ms tick 下 10 秒内同一源被抓 10 次）。map 的读写在
	// 调度 goroutine 与 worker goroutine 之间共享，所以受 mu 保护。
	inflight map[int64]struct{}

	// mu 同时保护 domainSem 与 inflight。
	//
	// 共用一把锁是有意的：两处都是「毫秒级、无 IO」的纯内存操作，分开两把锁只能
	// 换来更细的粒度，却会让「取信号量」和「登记 in-flight」无法放进同一个临界区，
	// 而这两件事在语义上必须一起完成（见 enqueueDue）。
	mu sync.Mutex

	// domainWait 是等同域锁的上限。生产值为 domainWaitTimeout，
	// 测试可把它压到毫秒级（SetDomainWait），否则一条测试要跑 15 秒。
	domainWait time.Duration

	// tick 是调度周期。生产值为 DefaultTick，测试可用 SetTick 压到毫秒级。
	tick time.Duration
}

// New 构造 Runner。logger 为 nil 时退回 slog 默认 logger。
func New(st *store.Store, fc *feed.Client, logger *slog.Logger) *Runner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{
		store:      st,
		feeds:      fc,
		log:        logger,
		workers:    DefaultWorkers,
		domainSem:  make(map[string]chan struct{}),
		inflight:   make(map[int64]struct{}),
		domainWait: domainWaitTimeout,
		tick:       DefaultTick,
	}
}

// Workers 返回 worker 池大小，供启动日志打印。
func (r *Runner) Workers() int { return r.workers }

// Tick 返回调度周期，供启动日志打印。
func (r *Runner) Tick() time.Duration { return r.tick }

// SetTick 覆盖调度周期。
//
// **只给测试用**：把 60s 压到毫秒级才能在单元测试里跑完一轮调度。
// 生产代码不要调用——tick 太密会让同一个源在两轮之间被重复排队
// （上一轮还没抓完，下一轮又把它取出来）。
//
// 必须在 Run 之前调用；Run 起来之后改它不会生效（值已经被 ticker 持有）。
func (r *Runner) SetTick(d time.Duration) {
	if d <= 0 {
		return
	}
	r.tick = d
}

// SetDomainWait 覆盖等同域锁的上限。
//
// **只给测试用**：生产值 15s 是给真实慢站点留的余量，压到毫秒级才能在单元测试里
// 稳定复现「等锁超时 → 延后」这条路径；否则一条测试要干等 15 秒。
//
// 同样必须在 Run 之前调用。非法值（<=0）忽略，保持原值。
func (r *Runner) SetDomainWait(d time.Duration) {
	if d <= 0 {
		return
	}
	r.domainWait = d
}

// SyncFeed 完成单个源的一次完整抓取：
// 同域限速 → 条件请求 → 解析 → 入库 → 裁旧 → 回写调度状态。
//
// 返回值是本次真正新增的文章数。同步函数，供调度 worker 与手动刷新接口共用。
//
// 304 未变更也走「成功」路径：error_count 归零、next_fetch_at 推后一个间隔。
// 源没变说明它是健康的，不该因为「没新内容」被退避。
func (r *Runner) SyncFeed(ctx context.Context, f store.Feed) (int, error) {
	host := hostOf(f.URL)

	release, err := r.acquireDomain(ctx, host)
	if err != nil {
		// 父 ctx 真的取消了（进程正在关闭）：静默返回、不写库。
		// 库可能已经在关，而且关闭流程不该给源累计任何状态。
		if ctx.Err() != nil {
			return 0, err
		}
		// 同域繁忙：延后，不记失败。同域拥塞是调度现象、不是源故障，
		// 计进 error_count 会把健康源推进 2 小时退避。
		if errors.Is(err, ErrDomainBusy) {
			r.deferFetch(ctx, f, host, time.Now().UTC())
			return 0, err
		}
		r.recordFailure(ctx, f, time.Now().UTC(), err)
		return 0, err
	}
	defer release()

	now := time.Now().UTC()

	result, err := r.feeds.Fetch(ctx, f.URL, f.ETag, f.LastModified)
	if err != nil {
		r.recordFailure(ctx, f, now, err)
		return 0, err
	}

	if result.NotModified {
		r.log.Debug("源未变更，跳过解析", "feed", f.ID, "url", safeURL(f.URL))
		if err := r.store.SaveFetchState(ctx, f.ID, f.ETag, f.LastModified,
			store.FormatTime(now), store.FormatTime(nextSuccess(now, f.IntervalMin)), 0, ""); err != nil {
			return 0, fmt.Errorf("保存抓取状态失败: %w", err)
		}
		// 304 也要裁一次旧：源长期不变时这里是唯一会走到的路径，不裁的话
		// 用户把上限调小之后可能永远等不到收敛（PATCH 那条是补一次，但多源
		// 并发下仍有窗口）。TrimEntries 内部有 COUNT 提前返回，没超上限时
		// 只是一次走索引的 COUNT，成本可忽略。
		r.trimEntries(ctx, f)
		return 0, nil
	}

	items := ingest.Items(result.Feed, result.FeedURL, now)

	// 先按全局关键字丢弃一遍（标题或正文命中即整条不要）。
	//
	// 放在入库之前、保留窗口过滤之前：命中关键字的条目连「写进库再删」这一步
	// 都不该走到，否则 inserted 会把它们算进去，前端据此弹「新增 N 篇」而列表
	// 里一篇都没有 —— 与 PLAN §5.6 第四条要避免的是同一类用户可见失真。
	//
	// 已知取舍（写在这里，避免以后被当成 bug 修）：
	//   - 只拦**新入库**的文章。已经在库里的旧文章不会被删，用户改了关键字
	//     之后不会看到文章突然消失；要清掉历史内容请用设置页的手动清理。
	//   - 正文只取源给的 summary/content。按需全文抓取（readability）拿到的
	//     正文不再二次过滤，因为那时文章已经入库、用户已经点开在读它了。
	items, filtered := r.dropFiltered(ctx, f, items)

	// 再丢掉「比保留窗口最旧一条还旧」的文章。
	// 顺序不能反：这批文章插进去也会被下面那步裁旧删掉，用户看不到。
	items, dropped := r.dropBeyondRetention(ctx, f, items)
	inserted, err := r.store.InsertEntries(ctx, f.ID, items)
	if err != nil {
		// 入库失败是本地故障（磁盘满、库损坏），不是「源抓取失败」，
		// 不计入 error_count，否则网络之外的故障会把源推进长时间退避。
		return 0, err
	}

	// 入库成功后立刻裁旧（PLAN §5 第 6 步）。
	r.trimEntries(ctx, f)

	// 空值回填：有些站只在内容变化时给新 ETag，稳定期返回空串。
	// 直接覆盖会把之前存下的校验值冲掉，导致下次必然 200 全量下载。
	etag := result.ETag
	if etag == "" {
		etag = f.ETag
	}
	lastModified := result.LastModified
	if lastModified == "" {
		lastModified = f.LastModified
	}

	if err := r.store.SaveFetchState(ctx, f.ID, etag, lastModified,
		store.FormatTime(now), store.FormatTime(nextSuccess(now, f.IntervalMin)), 0, ""); err != nil {
		return inserted, fmt.Errorf("保存抓取状态失败: %w", err)
	}

	r.log.Info("抓取完成", "feed", f.ID, "url", safeURL(f.URL), "inserted", inserted,
		"items", len(items)+dropped+filtered, "dropped", dropped, "filtered", filtered)
	return inserted, nil
}

// dropFiltered 丢掉标题或正文命中全局关键字的条目，返回保留部分与被过滤条数。
//
// 每轮抓取只读一次关键字（不是每条读一次）：配置很小，但一个源一轮几十条，
// 每条都去查库会把「一次抓取一次往返」变成几十次。
//
// 失败策略是「宁可多入库」：读配置失败只 Warn 并原样返回，绝不因为一次配置
// 读取失败就把整轮文章丢掉。反过来（失败就全丢）在磁盘瞬时抖动时会静默
// 吞掉新文章，而且用户完全无法察觉。
func (r *Runner) dropFiltered(ctx context.Context, f store.Feed, items []store.Entry) ([]store.Entry, int) {
	if len(items) == 0 {
		return items, 0
	}

	keywords, err := r.store.GetFilterKeywords(ctx)
	if err != nil {
		r.log.Warn("读取关键字过滤设置失败，本轮跳过过滤", "feed", f.ID, "err", err)
		return items, 0
	}
	if len(keywords) == 0 {
		return items, 0
	}

	kept := make([]store.Entry, 0, len(items))
	samples := make([]string, 0, filterLogSamples)
	filtered := 0
	for _, item := range items {
		keyword := matchedKeyword(item, keywords)
		if keyword == "" {
			kept = append(kept, item)
			continue
		}
		filtered++
		// 只留前几条样本：定位「是不是关键字设太宽」靠一两个例子就够，
		// 全量打出来会让一条日志变成几十行。
		if len(samples) < filterLogSamples {
			samples = append(samples, keyword+" ← "+truncate(item.Title, filterLogTitleBytes))
		}
	}
	if filtered > 0 {
		r.log.Info("按关键字过滤文章", "feed", f.ID, "url", safeURL(f.URL),
			"filtered", filtered, "matched", strings.Join(samples, " | "))
	}
	return kept, filtered
}

// matchedKeyword 返回命中的那个关键字，没命中返回空串。
//
// 匹配位置：标题，或正文的纯文本形式（ingest.PlainText 去标签 + 反转义 + 折叠空白）。
// 只比对正文的文本、不比对 HTML 源码，理由见 ingest.PlainText 的注释。
//
// 正文的纯文本是惰性计算的：标题命中时直接返回，省掉一次对整篇 HTML 的清洗 ——
// 一个源一轮几十条，这一步的省与不省是能测出来的差别。
func matchedKeyword(item store.Entry, keywords []string) string {
	title := strings.ToLower(item.Title)
	for _, keyword := range keywords {
		k := strings.ToLower(strings.TrimSpace(keyword))
		if k == "" {
			// 空关键字等于「匹配一切」，绝不能生效（NormalizeKeywords 已经滤掉，
			// 这里再兜一层是因为过滤规则的代价是「丢文章」，值得两道锁）。
			continue
		}
		if strings.Contains(title, k) {
			return keyword
		}
	}

	body := strings.ToLower(ingest.PlainText(item.Summary))
	for _, keyword := range keywords {
		k := strings.ToLower(strings.TrimSpace(keyword))
		if k == "" {
			continue
		}
		if strings.Contains(body, k) {
			return keyword
		}
	}
	return ""
}

// trimEntries 按源自己的 max_entries 裁一次旧，供抓取成功与 304 两条路径共用。
//
// 裁旧失败不当作抓取失败（所以只返回 nothing、只记日志）：
// 文章已经进库了用户能看；把 error_count 加一会让一个健康源被无谓地退避。
// 只 Warn 一笔，交给下一轮再裁。
func (r *Runner) trimEntries(ctx context.Context, f store.Feed) {
	maxEntries := store.ClampMaxEntries(f.MaxEntries)
	removed, err := r.store.TrimEntries(ctx, f.ID, maxEntries)
	if err != nil {
		r.log.Warn("裁旧失败，本轮跳过", "feed", f.ID, "url", safeURL(f.URL), "err", err)
		return
	}
	if removed > 0 {
		r.log.Info("裁旧完成", "feed", f.ID, "removed", removed, "max", maxEntries)
	}
}

// dropBeyondRetention 丢掉「不比当前保留窗口最旧一条更新」的 item，返回保留部分与被丢条数。
//
// 为什么要做：裁旧是物理删除、没有 tombstone 表，所以上一轮被裁掉的旧文下一轮
// 还会出现在源文档里。不过滤的话每轮都会「重插 N 条 + 再删 N 条」（写放大），
// 而且 inserted 会把这 N 条报给用户——前端 app.js 拿 inserted 弹「新增 N 篇」，
// 实际一篇新的都没有，是用户可见的数据失真。
//
// 语义等价性：被丢掉的 item 的 published_at 不比边界新，插进去也会被紧随的
// TrimEntries 删掉，可见结果完全一致，只是省掉插了又删。
//
// 边界规则（与 TrimEntries 的排序键严格对齐）：
//   - 只放行 **严格新于** boundary 的条目。等于边界的必须丢：保留窗口在边界
//     时间戳上只有一个槽位（边界那一行自己占着），放行 k 条并列的，第 2 条起
//     会在紧随的裁旧里被删掉，源文档每轮又送来同样这几条，于是永远收敛不了。
//   - 时间缺失（空串）一律保留：空串在字典序里小于任何时间，不特殊处理会被
//     当成「最旧」丢掉，那是唯一一条静默丢数据的路径。
//   - 窗口没满（ok=false）不过滤：正常站点的历史回填会一次性补几百篇旧文，
//     这时过滤会误杀。
//   - 用户把 max_entries 调大后边界自然下移，之前被丢的旧文下次抓取会重新
//     通过过滤并入库，无需迁移即可自愈。
//
// 查询失败时不过滤并返回原切片：宁可多写一次，也不能漏掉新文章。
func (r *Runner) dropBeyondRetention(ctx context.Context, f store.Feed, items []store.Entry) ([]store.Entry, int) {
	if len(items) == 0 {
		return items, 0
	}

	boundary, ok, err := r.store.RetentionBoundary(ctx, f.ID, store.ClampMaxEntries(f.MaxEntries))
	if err != nil {
		r.log.Warn("取保留窗口边界失败，本轮跳过过滤", "feed", f.ID, "err", err)
		return items, 0
	}
	if !ok {
		return items, 0
	}

	// 字符串比较即可：全库时间统一 RFC3339 秒级 UTC，字典序等于时间序。
	// 不去 parse 是为了避免在热路径上做 N 次时间解析。
	//
	// 只放行严格新于边界的时间戳。
	//
	// 不能用 >=：保留窗口在边界时间戳上只有一个槽位（边界那一行自己占着）。
	// 放行 k 条并列的，第 2 条起会在紧随的 TrimEntries 里被立刻删掉，
	// 于是源文档每轮都送来同样这几条 → 每轮「插 k-1 条 + 删 k-1 条」永不收敛，
	// inserted 每轮虚高，前端 toast 一直报新增而列表毫无变化。
	// 严格等于边界的那条会被丢，它本来也只能争那唯一一个槽位，可见结果一致。
	kept := make([]store.Entry, 0, len(items))
	dropped := 0
	for _, it := range items {
		if it.PublishedAt == "" || it.PublishedAt > boundary {
			kept = append(kept, it)
			continue
		}
		dropped++
	}
	if dropped > 0 {
		r.log.Debug("跳过窗口外旧文章", "feed", f.ID, "dropped", dropped, "boundary", boundary)
	}
	return kept, dropped
}

// Run 是调度循环：每 tick 把到期的源投给 worker 池，直到 ctx 结束。
//
// 启动时不立刻抓一遍（PLAN §8 第 3 步）：添加源时 POST /api/feeds 已经同步抓过
// 一次，进程重启后再补一轮全量抓取只会让启动瞬间打满网络。第一轮 tick 在
// 一个周期之后才发生。
//
// 返回即表示 ctx 已结束，所有 goroutine 都已退出。
func (r *Runner) Run(ctx context.Context) {
	r.log.Info("抓取调度器已启动", "workers", r.workers, "tick", r.tick.String(), "dueLimit", dueLimit)

	queue := make(chan store.Feed, queueCap)

	var wg sync.WaitGroup
	for i := 0; i < r.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.worker(ctx, queue)
		}()
	}

	ticker := time.NewTicker(r.tick)
	defer ticker.Stop()

	// 先关队列再等 worker：worker 的 select 里也有 ctx.Done()，
	// 关闭队列只是保证「没有残留的活被丢掉后无人生还」，两者都能退出。
	defer func() {
		close(queue)
		wg.Wait()
	}()

	for {
		select {
		case <-ctx.Done():
			r.log.Info("抓取调度器已停止")
			return
		case <-ticker.C:
			r.enqueueDue(ctx, queue)
		}
	}
}

// worker 消费队列。每个任务有独立的超时上下文，单源卡住不影响其它源。
func (r *Runner) worker(ctx context.Context, queue <-chan store.Feed) {
	for {
		select {
		case <-ctx.Done():
			return
		case f, ok := <-queue:
			if !ok {
				return
			}
			r.runOne(ctx, f)
			// 抓完才撤销 in-flight 登记：整个抓取期间这个源都占着登记，
			// 下一轮 tick 的 enqueueDue 就不会把它重复投进来。
			//
			// 放在抓取之后而不是出队之后，是这条去重的全部要害：出队即撤销的话，
			// 抓取还在飞的那几秒里下一轮 tick 照样能把它再排一次，
			// 去重就退化成了「只是缩短了一点窗口」。
			r.clearInflight(f.ID)
		}
	}
}

// runOne 抓一个源，并为失败补一条带真实调度状态的日志。
//
// 日志里刻意读回落库后的 error_count / next_fetch_at，而不是就地算：
// 运维要能一眼看出「这源被退了 10 分钟还是 2 小时」，也要能分辨
// 「同域拥塞延后 1 分钟」（error_count 不变）与「真失败」（error_count +1）。
// 就地算的话，同域繁忙那条会被算成一个并不存在的失败。
func (r *Runner) runOne(ctx context.Context, f store.Feed) {
	syncCtx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()

	_, err := r.SyncFeed(syncCtx, f)

	// 关闭流程里的取消不算「抓取失败」，不刷日志。
	if err == nil || ctx.Err() != nil {
		return
	}

	busy := errors.Is(err, ErrDomainBusy)
	state, getErr := r.store.GetFeed(ctx, f.ID)
	if getErr != nil {
		// 连状态都读不回来时也要留下失败痕迹，不能因为补不上字段就整条吞掉。
		r.log.Warn("定时抓取失败", "feed", f.ID, "url", safeURL(f.URL),
			"domain_busy", busy, "err", err, "state_err", getErr)
		return
	}
	r.log.Warn("定时抓取失败", "feed", f.ID, "url", safeURL(f.URL),
		"domain_busy", busy,
		"error_count", state.ErrorCount,
		"next_fetch_at", state.NextFetchAt,
		"err", err)
}

// enqueueDue 把到期的源投进队列。
//
// 非阻塞投递：队列满说明 worker 全在忙，这时继续投只会让本次 tick 卡住并
// 拖慢后续 tick。直接跳过本轮剩余（它们下一轮仍在 due 集合里，不会丢），
// 每轮最多打一条 Warn。
//
// 投递前先查 in-flight 表：上一轮排进去的源可能还在抓（抓取要几秒，tick 只要
// 一分钟甚至测试里的 20ms），它的 next_fetch_at 还没被写回未来，DueFeeds 会把
// 它再取出来一次。不去重的话同一个源会被反复排队，白打站点、白占 worker。
func (r *Runner) enqueueDue(ctx context.Context, queue chan<- store.Feed) {
	due, err := r.store.DueFeeds(ctx, store.FormatTime(time.Now()), dueLimit)
	if err != nil {
		// ctx 结束时驱动会返回 cancel 之类的中断错误，不必当成故障。
		if ctx.Err() == nil {
			r.log.Error("查询待抓取源失败", "err", err)
		}
		return
	}
	if len(due) == 0 {
		return
	}

	skipped, dup := 0, 0
	for _, f := range due {
		if !r.markInflight(f.ID) {
			// 同一个源还在飞：本轮跳过，它抓完会自己撤销登记。
			dup++
			continue
		}
		select {
		case queue <- f:
		default:
			// 队列满、没投出去：必须立刻撤销登记。否则这个源会永久卡在
			// in-flight 里，往后再也不会被排队——比重复排队严重得多。
			r.clearInflight(f.ID)
			skipped++
		}
	}
	if skipped > 0 {
		r.log.Warn("待抓队列已满，本轮跳过部分源", "skipped", skipped, "due", len(due), "workers", r.workers)
	}
	if dup > 0 {
		r.log.Debug("部分源仍在抓取中，本轮跳过", "dup", dup, "due", len(due))
	}
}

// markInflight 尝试把一个源登记为「正在飞」。已登记则返回 false。
//
// 登记与投递必须在同一个临界区里完成，否则两个调度轮次可能同时判断
// 「不在飞」并双双投递。这里用一把锁把「查表 + 置位」做成原子的，
// 投递本身在锁外做（channel 发送可能阻塞，不该持锁）。
func (r *Runner) markInflight(id int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.inflight[id]; ok {
		return false
	}
	r.inflight[id] = struct{}{}
	return true
}

// clearInflight 撤销登记。抓取结束（无论成败）或投递失败时调用。
func (r *Runner) clearInflight(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.inflight, id)
}

// acquireDomain 取同域信号量，返回释放函数。
//
// host 为空（地址解析失败）时不做限速：连域名都拿不到的源本来就抓不下来，
// 让它自己去撞超时即可，限速对它没有意义。
func (r *Runner) acquireDomain(ctx context.Context, host string) (func(), error) {
	if host == "" {
		return func() {}, nil
	}

	sem := r.semaphoreFor(host)
	timer := time.NewTimer(r.domainWait)
	defer timer.Stop()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-timer.C:
		// 等不到锁是「本轮抓不了」，不是「这个源坏了」：返回独立哨兵，
		// 由 SyncFeed 决定延后而不是记失败。
		return func() {}, fmt.Errorf("%w: %s 等待超过 %s", ErrDomainBusy, host, r.domainWait)
	case <-ctx.Done():
		return func() {}, fmt.Errorf("同域等待取消: %s: %w", host, ctx.Err())
	}
}

// semaphoreFor 懒创建某个域的信号量。
//
// map 的 key 数量上限就是订阅源涉及的域名数（几十个量级），不做回收：
// 回收需要引用计数，而这里的内存开销可以忽略。
func (r *Runner) semaphoreFor(host string) chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()

	sem, ok := r.domainSem[host]
	if !ok {
		sem = make(chan struct{}, 1)
		r.domainSem[host] = sem
	}
	return sem
}

// recordFailure 记录一次失败：error_count + 1，next_fetch_at 按退避表推后。
//
// 写库失败只记日志：抓取失败的原始错误更重要，不能因为记账失败就把它吞掉。
func (r *Runner) recordFailure(ctx context.Context, f store.Feed, now time.Time, cause error) {
	errCount := f.ErrorCount + 1
	next := nextFailure(now, f.IntervalMin, errCount)
	reason := truncate(cause.Error(), maxErrLen)

	// 失败必须留痕：运维只看得到日志，"这源被退了 10 分钟还是 2 小时"要能一眼看出来。
	r.log.Warn("抓取失败，已安排退避", "feed", f.ID, "host", hostOf(f.URL),
		"error_count", errCount, "next_fetch_at", store.FormatTime(next), "err", reason)

	// 失败时保留旧 etag / last_modified：它们描述的是「上次成功那一版的指纹」，
	// 清掉会让恢复后的第一次抓取变成全量下载。
	if err := r.store.SaveFetchState(ctx, f.ID, f.ETag, f.LastModified,
		store.FormatTime(now), store.FormatTime(next), errCount, reason); err != nil {
		r.log.Error("记录抓取失败状态失败", "feed", f.ID, "err", err)
	}
}

// deferFetch 把这次抓取推后一分钟重排，不动 error_count。
//
// 用于「同域繁忙」：这是调度层面的拥塞，不是源故障。把它计成失败会让一个完全
// 健康的源被推上指数退避（10 次后 2 小时），而它其实只是排在同域队列后面。
//
// error_count 原样传回（不 +1 也不清零）：清零会掩盖之前真实存在的失败，
// +1 会制造出并不存在的失败。etag / last_modified 同样原样保留。
func (r *Runner) deferFetch(ctx context.Context, f store.Feed, host string, now time.Time) {
	next := now.Add(deferDelay)

	r.log.Info("同域繁忙，延后一分钟再试", "feed", f.ID, "host", host,
		"next_fetch_at", store.FormatTime(next), "error_count", f.ErrorCount)

	if err := r.store.SaveFetchState(ctx, f.ID, f.ETag, f.LastModified,
		store.FormatTime(now), store.FormatTime(next), f.ErrorCount, f.LastError); err != nil {
		r.log.Error("记录延后重试状态失败", "feed", f.ID, "err", err)
	}
}

// nextSuccess 是成功后的下次抓取时间：now + 该源自己的刷新间隔。
func nextSuccess(now time.Time, intervalMin int) time.Time {
	return now.Add(time.Duration(store.ClampInterval(intervalMin)) * time.Minute)
}

// nextFailure 是失败后的下次抓取时间：now + max(间隔, 退避值)。
//
// 取大而不是直接覆盖成退避值：如果用户把某个源设成最高档 60 分钟一次，
// 那么失败 1 次（退避 5 分钟）也不该把它提前到 5 分钟后就重试——
// 那是用户明确不想看到的频率。
func nextFailure(now time.Time, intervalMin, errCount int) time.Time {
	wait := time.Duration(store.ClampInterval(intervalMin)) * time.Minute

	idx := errCount - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(backoff) {
		idx = len(backoff) - 1
	}
	if b := backoff[idx]; b > wait {
		wait = b
	}
	return now.Add(wait)
}

// hostOf 取小写 hostname（不含端口）作为同域限速的 key。
//
// 不带端口是有意的：同一个站点的 80/443 两个入口照样会被站点识别成同一来源，
// 限速应该按站点算，不按端口算。解析失败返回空串，表示不限速。
func hostOf(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// safeURL 只保留 scheme://host/path，丢掉 query 与 fragment。
//
// 订阅地址常把私有令牌放在 ?key= 里（也有站点用 ?token=、?auth=），整条打进日志
// 等于把凭据写进磁盘、写进 docker logs。日志里一律用这个函数，别用裸 URL。
//
// **只用于日志**：入库、发请求、拼代理地址必须用原始地址，脱敏会破坏功能。
//
// 解析失败返回 "<invalid>"：调用点大多是日志，给一个明确的标记比空串好排查。
func safeURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return "<invalid>"
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	return u.String()
}

// truncate 把错误信息裁到可控长度，避免异常长的文本塞满 feeds.last_error。
// 按 rune 边界裁，别把中文切成半个字符。
func truncate(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
