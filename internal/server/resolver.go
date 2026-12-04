package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// resolver 负责「把一首歌变成一份真正能播的参数」。
//
// 抽出来是因为播放和批量探测要做同一件事：先验当前源，不行就并发换源再验。
// 两边共用同一段逻辑，探测结论才和实际播放一致；否则会出现「列表说能播、
// 点播放却失败」的错配，比不标记更糟。
type resolver struct {
	client    jsonGetter
	switchTo  []string // 换源候选平台，按优先级
	threshold float64  // 换源匹配分数下限
}

// resolvedPlay 是一次成功解析的结果。
//
// params 可能与入参不同：原源没音源时要换成别的平台的 id。
type resolvedPlay struct {
	params       playParams
	inspect      inspectResult
	switchedFrom string
}

func (r *resolver) inspect(ctx context.Context, p playParams) (inspectResult, error) {
	q := url.Values{}
	q.Set("id", p.ID)
	q.Set("source", p.Source)
	q.Set("name", p.Name)
	q.Set("artist", p.Artist)
	q.Set("duration", strconv.Itoa(p.Duration))
	q.Set("extra", p.Extra)

	var out inspectResult
	if err := r.client.GetJSON(ctx, "/music/inspect", q, &out); err != nil {
		return out, err
	}
	return out, nil
}

// resolve 返回一份确认能播的参数。
//
// 失败时返回的错误统一是 ErrUpstreamUnplayable（拿不到音源），
// 上游不可达/超时这类问题原样往上抛——调用方要能区分「这歌没源」和
// 「这会儿连不上」，否则会把临时故障当成歌坏了。
func (r *resolver) resolve(ctx context.Context, p playParams) (resolvedPlay, error) {
	ins, err := r.inspect(ctx, p)
	if err != nil {
		return resolvedPlay{}, err
	}
	if ins.Valid {
		return resolvedPlay{params: p, inspect: ins}, nil
	}

	best, _, switchErr := r.bestSwitch(ctx, p)
	if switchErr != nil {
		return resolvedPlay{}, switchErr
	}
	// 换源后重新预检，确保新地址真的可播，而不是只凭搜索匹配分。
	ins, err = r.inspect(ctx, best)
	if err != nil || !ins.Valid {
		return resolvedPlay{}, httpx.ErrUpstreamUnplayable.Wrap(fmt.Errorf("换源后预检仍失败"))
	}
	return resolvedPlay{params: best, inspect: ins, switchedFrom: p.Source}, nil
}

// bestSwitch 并发询问候选平台，返回 score 达标的最高分。
func (r *resolver) bestSwitch(ctx context.Context, p playParams) (playParams, string, error) {
	type candidate struct {
		params playParams
		score  float64
		name   string
	}
	ch := make(chan candidate, len(r.switchTo))
	var wg sync.WaitGroup

	for _, target := range r.switchTo {
		if strings.EqualFold(target, p.Source) {
			continue
		}
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			q := url.Values{}
			q.Set("name", p.Name)
			q.Set("artist", p.Artist)
			q.Set("source", p.Source)
			q.Set("target", target)
			q.Set("duration", strconv.Itoa(p.Duration))
			var out switchResult
			if err := r.client.GetJSON(ctx, "/music/switch_source", q, &out); err != nil {
				return
			}
			if out.Score < r.threshold || out.ID == "" {
				return
			}
			extraJSON := ""
			if len(out.Extra) > 0 {
				if b, err := json.Marshal(out.Extra); err == nil {
					extraJSON = string(b)
				}
			}
			ch <- candidate{
				params: playParams{
					Source:   out.Source,
					ID:       out.ID,
					Name:     out.Name,
					Artist:   out.Artist,
					Album:    out.Album,
					Duration: out.Duration,
					Cover:    out.Cover,
					Extra:    extraJSON,
				},
				score: out.Score,
				name:  target,
			}
		}(target)
	}
	go func() { wg.Wait(); close(ch) }()

	var best candidate
	found := false
	for c := range ch {
		if !found || c.score > best.score {
			best = c
			found = true
		}
	}
	if !found {
		return p, "", httpx.ErrUpstreamUnplayable.Wrap(fmt.Errorf("候选源均未达到分数阈值 %.2f", r.threshold))
	}
	return best.params, best.name, nil
}

// isUnplayable 判断错误是不是「这首歌确实没音源」，而不是临时故障。
func isUnplayable(err error) bool {
	if err == nil {
		return false
	}
	if e, ok := httpx.As(err); ok {
		return e.Code == httpx.CodeUpstreamUnplayable
	}
	return false
}

// isTimeout 判断错误是否由超时/取消引起。
//
// 批量探测里这类结果只能算「没探出来」，不能标成没音源：NAS 弱网、
// 上游限流都会走到这里，标死了用户就再也点不进去。
func isTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	if e, ok := httpx.As(err); ok {
		return e.Code == httpx.CodeUpstreamTimeout ||
			e.Code == httpx.CodeUpstreamUnreachable
	}
	return false
}
