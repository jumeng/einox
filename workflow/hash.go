package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
)

// canonicalJSON 键序规范化编码(对位上游 canonicalJson:对象键按 code point
// 排序——Go encoding/json 对 map[string]any 已按键排序,故经「解码归一再编码」
// 即得;数字经 json.Number 保形)。同值不同书写归一,是内容哈希的前提。
func canonicalJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var norm any
	if err := dec.Decode(&norm); err != nil {
		return nil, err
	}
	return json.Marshal(norm)
}

// fnv1a 32 位 FNV-1a(8 位十六进制;对位上游 fnv1a——刻意不用 crypto:哈希仅
// 作防御性一致性校验(resume 幂等/amend 缓存导入),非密码学面)。
func fnv1a(b []byte) string {
	h := fnv.New32a()
	_, _ = h.Write(b)
	return fmt.Sprintf("%08x", h.Sum32())
}

// InputHash 内容哈希=fnv1a(canonicalJSON(v))。对位上游 inputHash:ask 指令
// →input_hash 落节点行;journal 命中时防御性校验,不一致即 fail(哈希不匹配
// =图与历史分歧,重放不可信)。
func InputHash(v any) string {
	b, err := canonicalJSON(v)
	if err != nil {
		return ""
	}
	return fnv1a(b)
}

// topoSort 站点拓扑排序(Kahn;返回序或环错误)。环=图非法,Submit 期拒绝。
func topoSort(steps []Step) ([]string, error) {
	idx := make(map[string]int, len(steps))
	for i, s := range steps {
		idx[s.SiteID] = i
	}
	deg := make([]int, len(steps))
	adj := make([][]int, len(steps))
	for _, s := range steps {
		for _, d := range s.Depends {
			j, ok := idx[d]
			if !ok {
				return nil, fmt.Errorf("workflow: 步 %s 依赖不存在的站点 %s", s.SiteID, d)
			}
			adj[j] = append(adj[j], idx[s.SiteID])
			deg[idx[s.SiteID]]++
		}
	}
	var q []int
	for i, d := range deg {
		if d == 0 {
			q = append(q, i)
		}
	}
	sort.Ints(q)
	var order []string
	for len(q) > 0 {
		i := q[0]
		q = q[1:]
		order = append(order, steps[i].SiteID)
		next := adj[i]
		sort.Ints(next)
		for _, j := range next {
			deg[j]--
			if deg[j] == 0 {
				q = append(q, j)
			}
		}
	}
	if len(order) != len(steps) {
		return nil, fmt.Errorf("workflow: 执行图存在依赖环(%d/%d 站点不可达)", len(order), len(steps))
	}
	return order, nil
}
