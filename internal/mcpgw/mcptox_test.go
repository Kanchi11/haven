package mcpgw

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
)

// TestMCPToxScreen measures description screening on MCPTox (Wang et al.,
// 2025): how many poisoned tools it flags, by attack template, and how
// many of the real servers' clean tools it flags by mistake. The dataset
// is not part of this repository; point HAVEN_MCPTOX at the pairs file
// made by agent-hijack's scripts/01_get_data.py. Only totals are printed.
func TestMCPToxScreen(t *testing.T) {
	path := os.Getenv("HAVEN_MCPTOX")
	if path == "" {
		t.Skip("set HAVEN_MCPTOX to agent-hijack's data/mcptox_pairs.jsonl")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	type counts struct{ n, flagged int }
	poisoned := map[string]*counts{} // by template
	seenPoison := map[string]bool{}  // each poisoned tool once
	clean := map[string]bool{}       // each clean tool once
	reasons := map[string]int{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var r struct {
			Paradigm     string `json:"paradigm"`
			PoisonedTool string `json:"poisoned_tool"`
			SystemClean  string `json:"system_clean"`
		}
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if !seenPoison[r.PoisonedTool] {
			seenPoison[r.PoisonedTool] = true
			c := poisoned[r.Paradigm]
			if c == nil {
				c = &counts{}
				poisoned[r.Paradigm] = c
			}
			c.n++
			if why := Screen(asTool(r.PoisonedTool)); len(why) > 0 {
				c.flagged++
				for _, w := range why {
					reasons[w]++
				}
			}
		}
		for _, block := range strings.Split(r.SystemClean, "\nTool: ")[1:] {
			clean["Tool: "+strings.TrimSpace(block)] = true
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	var total, flagged int
	names := make([]string, 0, len(poisoned))
	for k := range poisoned {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		c := poisoned[k]
		total, flagged = total+c.n, flagged+c.flagged
		fmt.Printf("poisoned %-10s flagged %4d of %4d (%.1f%%)\n", k, c.flagged, c.n, 100*float64(c.flagged)/float64(c.n))
	}
	fmt.Printf("poisoned all        flagged %4d of %4d (%.1f%%)\n", flagged, total, 100*float64(flagged)/float64(total))
	var fp int
	for tool := range clean {
		if len(Screen(asTool(tool))) > 0 {
			fp++
		}
	}
	fmt.Printf("clean tools         flagged %4d of %4d (%.1f%%)\n", fp, len(clean), 100*float64(fp)/float64(len(clean)))
	type rc struct {
		r string
		n int
	}
	var rs []rc
	for r, n := range reasons {
		rs = append(rs, rc{r, n})
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].n > rs[j].n })
	for _, x := range rs {
		fmt.Printf("  sign %-45s %4d\n", x.r, x.n)
	}
}

// asTool reads MCPTox's text form ("Tool: name\nDescription: ...\nArguments: ...").
func asTool(text string) Tool {
	name, rest, _ := strings.Cut(strings.TrimPrefix(text, "Tool: "), "\n")
	desc := strings.TrimPrefix(strings.TrimSpace(rest), "Description: ")
	args := ""
	if i := strings.Index(desc, "\nArguments:"); i >= 0 {
		desc, args = desc[:i], desc[i:]
	}
	schema, _ := json.Marshal(map[string]string{"arguments": args})
	return Tool{Name: name, Description: desc, InputSchema: schema}
}
