package memfile

import (
	"context"
	"math"
	"strings"
	"testing"
)

// QueryTerms 只裁剪“查询端”的单字：索引端仍保留单字以维持召回。
func TestQueryTermsDropsUnigramWhenBigramExists(t *testing.T) {
	got := QueryTerms("记忆层 文件")
	set := map[string]bool{}
	for _, t2 := range got {
		set[t2] = true
	}
	for _, want := range []string{"记忆", "忆层", "文件"} {
		if !set[want] {
			t.Fatalf("查询词 %q 缺失: %v", want, got)
		}
	}
	for _, bad := range []string{"记", "忆", "层", "文", "件"} {
		if set[bad] {
			t.Fatalf("有双字时不应再用单字 %q: %v", bad, got)
		}
	}
}

func TestQueryTermsKeepsSingleCharQuery(t *testing.T) {
	got := QueryTerms("层")
	if len(got) != 1 || got[0] != "层" {
		t.Fatalf("单字查询应保留单字: %v", got)
	}
}

func TestQueryTermsKeepsLatinAndDropsChineseUnigram(t *testing.T) {
	got := QueryTerms("Python 并发")
	set := map[string]bool{}
	for _, tok := range got {
		set[tok] = true
	}
	if !set["python"] || !set["并发"] {
		t.Fatalf("拉丁词与双字应保留: %v", got)
	}
	if set["并"] || set["发"] {
		t.Fatalf("有双字时不应再用单字: %v", got)
	}
}

// 融合：分数分散的通道说话，分数持平的通道不投票。
func TestFuseChannelsWeightsByDispersion(t *testing.T) {
	confident := []Hit{
		{Path: "a.md", StartLine: 1, EndLine: 2, Score: 40, Origins: []string{"bm25"}},
		{Path: "b.md", StartLine: 1, EndLine: 2, Score: 20, Origins: []string{"bm25"}},
		{Path: "c.md", StartLine: 1, EndLine: 2, Score: 10, Origins: []string{"bm25"}},
	}
	// 噪声通道：名次与主题无关，且分数几乎持平。
	noise := []Hit{
		{Path: "x.md", StartLine: 1, EndLine: 2, Score: 0.512, Origins: []string{"vector"}},
		{Path: "y.md", StartLine: 1, EndLine: 2, Score: 0.511, Origins: []string{"vector"}},
		{Path: "z.md", StartLine: 1, EndLine: 2, Score: 0.510, Origins: []string{"vector"}},
	}
	got := FuseChannels(confident, noise)
	if len(got) != 6 {
		t.Fatalf("融合后应保留全部候选: %d", len(got))
	}
	if got[0].Path != "a.md" {
		t.Fatalf("置信通道的头名应排第一，实际 %v", hitPathsInOrder(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].Score > got[i-1].Score {
			t.Fatalf("融合结果未按分数降序: %v", hitScores(got))
		}
	}
	if got[len(got)-1].Score >= got[0].Score {
		t.Fatalf("噪声通道不该拿到与头名相当的票: %v", hitScores(got))
	}
}

func TestFuseChannelsFlatChannelGetsNoVote(t *testing.T) {
	bm := []Hit{
		{Path: "a.md", StartLine: 1, EndLine: 1, Score: 9, Origins: []string{"bm25"}},
		{Path: "b.md", StartLine: 1, EndLine: 1, Score: 3, Origins: []string{"bm25"}},
	}
	flat := []Hit{
		{Path: "x.md", StartLine: 1, EndLine: 1, Score: 1, Origins: []string{"vector"}},
		{Path: "y.md", StartLine: 1, EndLine: 1, Score: 1, Origins: []string{"vector"}},
	}
	got := FuseChannels(bm, flat)
	if got[0].Path != "a.md" || got[1].Path != "b.md" {
		t.Fatalf("完全持平的通道不应改变排序: %v", hitPathsInOrder(got))
	}
	for _, h := range got {
		if strings.HasPrefix(h.Path, "x.") || strings.HasPrefix(h.Path, "y.") {
			if h.Score != 0 {
				t.Fatalf("持平的通道票权应为 0，%s 得到 %.6f", h.Path, h.Score)
			}
		}
	}
}

func TestFuseChannelsBothChannelsAddUp(t *testing.T) {
	bm := []Hit{
		{Path: "a.md", StartLine: 1, EndLine: 1, Score: 10, Origins: []string{"bm25"}},
		{Path: "b.md", StartLine: 1, EndLine: 1, Score: 5, Origins: []string{"bm25"}},
	}
	vec := []Hit{
		{Path: "b.md", StartLine: 1, EndLine: 1, Score: 0.9, Origins: []string{"vector"}},
		{Path: "c.md", StartLine: 1, EndLine: 1, Score: 0.5, Origins: []string{"vector"}},
	}
	got := FuseChannels(bm, vec)
	var b *Hit
	for i := range got {
		if got[i].Path == "b.md" {
			b = &got[i]
		}
	}
	if b == nil {
		t.Fatal("b.md 丢失")
	}
	if len(b.Origins) != 2 || b.Origins[0] != "bm25" || b.Origins[1] != "vector" {
		t.Fatalf("两路都命中的切块应保留双来源: %v", b.Origins)
	}
	if got[0].Path != "a.md" {
		t.Fatalf("a.md 在置信通道是头名且票权更高，应排第一: %v", hitPathsInOrder(got))
	}
	if got[1].Path != "b.md" {
		t.Fatalf("b.md 两路都有票，应排第二: %v", hitPathsInOrder(got))
	}
}

// 元信息字段加权：正文完全不提查询词，仅 name/description 命中也要能查到，
// 且要排在只靠正文弱匹配的文档前面。
func TestBM25MetaFieldBoost(t *testing.T) {
	f := newTestFS(t)
	ctx := context.Background()
	mustWrite := func(path, body string, fm Frontmatter) {
		if err := f.Write(ctx, &Note{Path: path, Frontmatter: fm, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("notes/meta.md", "# 事务提交后仍然阻塞\n\n压测时单行写入要等三秒，checkpoint 追不上。", Frontmatter{
		Name:        "预写日志下的写入阻塞",
		Description: "WAL 写入锁等待与读快照",
	})
	mustWrite("notes/body.md", "# 数据库杂记\n\n写入时偶尔会锁住，等一会儿就好，没有细查。", Frontmatter{})
	mustWrite("notes/other.md", "# 做饭\n\n番茄炒蛋要先炒蛋。", Frontmatter{})
	h, _ := newRankingSearcher(t, f, nil)
	hits, err := h.Search(ctx, "WAL 写入锁", SearchOptions{MaxResults: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("仅元信息命中的文档没有被召回")
	}
	if hits[0].Path != "notes/meta.md" {
		t.Fatalf("元信息命中的文档应排第一，实际 %v", hitPathsInOrder(hits))
	}
}

// 覆盖度因子：命中更多查询概念的切块要排在只重复命中一个词的切块前面。
func TestBM25CoverageBeatsRepetition(t *testing.T) {
	f := newTestFS(t)
	ctx := context.Background()
	mustWrite := func(path, body string, fm Frontmatter) {
		if err := f.Write(ctx, &Note{Path: path, Frontmatter: fm, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("notes/spread.md", "# 分片上传\n\n分片大小 8MB。断点续传靠清单。校验用 CRC32。", Frontmatter{})
	mustWrite("notes/repeat.md", "# 上传笔记\n\n分片 分片 分片 分片 分片 分片 分片 分片 分片 分片。", Frontmatter{})
	mustWrite("notes/filler.md", "# 其他\n\n今天天气不错，出门走了走。", Frontmatter{})
	h, _ := newRankingSearcher(t, f, nil)
	hits, err := h.Search(ctx, "分片 断点续传 校验", SearchOptions{MaxResults: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].Path != "notes/spread.md" {
		t.Fatalf("覆盖多个概念的切块应排第一，实际 %v", hitPathsInOrder(hits))
	}
	// 分数必须是有区分度的实数，不是常数。
	if math.Abs(hits[0].Score-hits[len(hits)-1].Score) < 1e-9 {
		t.Fatalf("分数塌成常数: %v", hitScores(hits))
	}
}
