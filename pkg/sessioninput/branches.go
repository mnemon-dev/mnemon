package sessioninput

import "fmt"

// A retained fork owns only the suffix from its first divergent message.
// Retry alternatives withdraw their old locators from the original Source.
type branchNode struct {
	key, parent            string
	user, channel, enabled bool
}

type assignment struct {
	idx           int
	owner, parent string
}

// A forest or a linear log stays with the provider's ordinary projection.
// On a single-root DAG, visit parents before children; do not recurse on
// untrusted or very long transcripts.
func branches(base string, nodes []branchNode, claude bool) ([]assignment, bool, error) {
	index := make(map[string]int, len(nodes))
	for i, n := range nodes {
		if n.key == "" {
			return nil, false, nil
		}
		if _, dup := index[n.key]; dup {
			return nil, false, nil
		}
		index[n.key] = i
	}
	kids := make([][]int, len(nodes))
	var order []int
	fork := false
	for i, n := range nodes {
		p, ok := index[n.parent]
		if !ok {
			order = append(order, i)
			continue
		}
		kids[p] = append(kids[p], i)
		fork = fork || len(kids[p]) > 1
	}
	if len(order) != 1 || !fork {
		return nil, false, nil
	}
	for i := 0; i < len(order); i++ {
		order = append(order, kids[order[i]]...)
	}
	if len(order) != len(nodes) {
		return nil, false, fmt.Errorf("cycle in session branches")
	}
	weight, channel, maxIdx := make([]int, len(nodes)), make([]int, len(nodes)), make([]int, len(nodes))
	for k := len(order) - 1; k >= 0; k-- {
		i := order[k]
		maxIdx[i] = i
		if nodes[i].user {
			weight[i]++
			if nodes[i].channel {
				channel[i]++
			}
		}
		for _, c := range kids[i] {
			weight[i] += weight[c]
			channel[i] += channel[c]
			if maxIdx[c] > maxIdx[i] {
				maxIdx[i] = maxIdx[c]
			}
		}
	}
	owner := make([]string, len(nodes))
	owner[order[0]] = base
	parents := map[string]string{}
	out := make([]assignment, 0, len(nodes))
	for _, i := range order {
		own := owner[i]
		out = append(out, assignment{i, own, parents[own]})
		children := kids[i]
		if own == "" || len(children) == 0 {
			continue
		}
		main := len(children) - 1
		keepForks := true
		if len(children) > 1 {
			if claude {
				first := children[0]
				keepForks = weight[first] > 3
				if weight[first]-channel[first] > 3 {
					main = 0
				} else {
					best := children[main]
					for j, c := range children {
						if maxIdx[c] > maxIdx[best] {
							best = c
							main = j
						}
					}
				}
			} else {
				for j := len(children) - 1; j >= 0; j-- {
					if nodes[children[j]].enabled {
						main = j
						break
					}
				}
			}
		}
		for j, c := range children {
			if j == main {
				owner[c] = own
			} else if keepForks {
				owner[c] = base + "-" + nodes[c].key
				parents[owner[c]] = own
			}
		}
	}
	return out, true, nil
}

func (r *lineReader) claudeBranches() (bool, error) {
	graph := make([]branchNode, len(r.tree))
	for i, n := range r.tree {
		graph[i] = branchNode{key: n.key, parent: n.parent, user: n.weight, channel: n.channel}
	}
	plan, branched, err := branches(r.t.id, graph, true)
	if err != nil || !branched {
		return branched, err
	}
	for _, a := range plan {
		n := r.tree[a.idx]
		if a.owner != r.t.id {
			m := n.msg
			m.id = n.key
			r.t.retract(m)
		}
		if a.owner == "" {
			continue
		}
		t := r.s.stream(a.owner)
		t.identified = true
		t.link(a.parent, "fork")
		if n.msg.role != "" && !n.dropped {
			t.curByteOffset, t.curByteLen, t.curLineNo = n.msg.byteOffset, n.msg.byteLen, n.msg.lineNo
			t.publish(n.key, n.msg.role, n.msg.text, n.msg.at, n.msg.phase)
		}
	}
	return true, nil
}
