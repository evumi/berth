package gitsrc

import (
	"context"
	"fmt"
	"strings"
)

const (
	maxSymlinks          = 10000
	maxSymlinkHops       = 40 // Linux follows at most 40 links per lookup
	maxSymlinkTarget     = 4096
	maxSymlinkComponents = 256       // per link target
	maxResolveSteps      = 1_000_000 // path components resolved per tree, all links together
)

// The resolver works on a trie of the tree's link paths. A position is (trie node, off):
// the deepest trie directory on the path and how many plain components lie below it. Below a
// node with no trie children there are no links, so those components need no lookup, and ".."
// walks back up through parent pointers. Each link's resolution is computed once and reused
// by every path that crosses it, and every component costs O(1), so the whole tree costs at
// most maxResolveSteps steps whatever its shape.

type trieKey struct {
	parent int32
	name   string
}

type linkResolver struct {
	ctx    context.Context
	child  map[trieKey]int32
	parent []int32
	link   []int32 // per node: index into targets, or -1
	target []string
	memo   []linkResult
	steps  int
}

type linkState uint8

const (
	unresolved linkState = iota
	resolving
	resolved
)

type linkResult struct {
	state linkState
	node  int32
	off   int
	hops  int
	err   error
}

// errSymlink is the reason a link is refused; checkSymlinks wraps it in ErrPathEscape.
type errSymlink string

func (e errSymlink) Error() string { return string(e) }

const (
	errOutside  = errSymlink("points outside the repository")
	errTooMany  = errSymlink("follows too many links")
	errTooLarge = errSymlink("target is too long")
	errBudget   = errSymlink("tree has too many symlink path components to resolve")
)

func newLinkResolver(ctx context.Context, links map[string]string) *linkResolver {
	r := &linkResolver{
		ctx:    ctx,
		child:  map[trieKey]int32{},
		parent: []int32{-1},
		link:   []int32{-1},
	}
	for name, t := range links {
		n := r.node(name)
		r.link[n] = int32(len(r.target))
		r.target = append(r.target, t)
	}
	r.memo = make([]linkResult, len(r.target))
	return r
}

// node returns the trie node for a link-free directory path, creating it.
func (r *linkResolver) node(p string) int32 {
	var cur int32
	for _, c := range strings.Split(p, "/") {
		if c == "" || c == "." {
			continue
		}
		k := trieKey{cur, c}
		n, ok := r.child[k]
		if !ok {
			n = int32(len(r.parent))
			r.child[k] = n
			r.parent = append(r.parent, cur)
			r.link = append(r.link, -1)
		}
		cur = n
	}
	return cur
}

func validTarget(t string) error {
	switch {
	case t == "" || strings.HasPrefix(t, "/") || strings.ContainsRune(t, 0):
		return errOutside
	case len(t) > maxSymlinkTarget || strings.Count(t, "/") >= maxSymlinkComponents:
		return errTooLarge
	}
	return nil
}

// resolveLink resolves link l (an index into targets) from its own directory.
func (r *linkResolver) resolveLink(l int32, linkNode int32, depth int) linkResult {
	m := &r.memo[l]
	switch m.state {
	case resolved:
		return *m
	case resolving:
		return linkResult{err: errTooMany} // a loop: the kernel reports ELOOP
	}
	if depth > maxSymlinkHops {
		return linkResult{err: errTooMany}
	}
	m.state = resolving
	res := r.walk(r.parent[linkNode], 0, r.target[l], depth)
	res.state = resolved
	r.memo[l] = res
	return res
}

// walk resolves target from position (node, off).
func (r *linkResolver) walk(node int32, off int, target string, depth int) linkResult {
	if err := validTarget(target); err != nil {
		return linkResult{err: err}
	}
	hops := 0
	for _, c := range strings.Split(target, "/") {
		r.steps++
		if r.steps > maxResolveSteps {
			return linkResult{err: errBudget}
		}
		if r.steps%4096 == 0 {
			if err := r.ctx.Err(); err != nil {
				return linkResult{err: err}
			}
		}
		switch c {
		case "", ".":
			continue
		case "..":
			switch {
			case off > 0:
				off--
			case node == 0:
				return linkResult{err: errOutside}
			default:
				node = r.parent[node]
			}
			continue
		}
		if off > 0 {
			off++
			continue
		}
		n, ok := r.child[trieKey{node, c}]
		if !ok {
			off = 1
			continue
		}
		if l := r.link[n]; l >= 0 {
			sub := r.resolveLink(l, n, depth+1)
			if sub.err != nil {
				return linkResult{err: sub.err}
			}
			hops += 1 + sub.hops
			if hops > maxSymlinkHops || depth+hops > maxSymlinkHops {
				return linkResult{err: errTooMany}
			}
			node, off = sub.node, sub.off
			continue
		}
		node = n
	}
	return linkResult{node: node, off: off, hops: hops}
}

// checkSymlinks resolves every link of the tree through the others, the way the kernel would
// on the checked-out worktree, and refuses any that leaves the repository root.
func checkSymlinks(ctx context.Context, links map[string]string) error {
	r := newLinkResolver(ctx, links)
	for name := range links {
		n := r.node(name)
		if res := r.resolveLink(r.link[n], n, 0); res.err != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("%w: symlink %q %v", ErrPathEscape, name, res.err)
		}
	}
	return nil
}

// symlinkWithin reports whether the link name -> target, followed through links, stays inside
// the repository root.
func symlinkWithin(links map[string]string, name, target string) bool {
	all := make(map[string]string, len(links)+1)
	for k, v := range links {
		all[k] = v
	}
	all[name] = target
	r := newLinkResolver(context.Background(), all)
	n := r.node(name)
	return r.resolveLink(r.link[n], n, 0).err == nil
}
