package http2

import (
	"strings"
	"sync"
)

type ConnSet struct {
	rw       sync.RWMutex
	internal map[DirectConn]int
}

func NewConnSet() *ConnSet {
	return &ConnSet{internal: make(map[DirectConn]int)}
}

func (set *ConnSet) Add(c DirectConn) {
	set.rw.Lock()
	defer set.rw.Unlock()

	set.internal[c] = 1
}

func (set *ConnSet) AddAll(cons []DirectConn) {
	set.rw.Lock()
	defer set.rw.Unlock()

	for _, conn := range cons {
		set.internal[conn] = 1
	}
}

func (set *ConnSet) Has(c DirectConn) bool {
	set.rw.RLock()
	defer set.rw.RUnlock()

	_, ok := set.internal[c]
	return ok
}

func (set *ConnSet) Remove(c DirectConn) {
	set.rw.Lock()
	defer set.rw.Unlock()

	delete(set.internal, c)
}

func (set *ConnSet) RemoveAll(other *ConnSet) {
	conns := other.ToArray()

	set.rw.Lock()
	defer set.rw.Unlock()

	for _, conn := range conns {
		delete(set.internal, conn)
	}
}

// RetainAll 只保留同时存在于 other 中的连接
func (set *ConnSet) RetainAll(other *ConnSet) {
	// 不能同时持有两把锁，也不能在持有读锁时再次获取读锁，否则可能死锁
	keep := make(map[DirectConn]struct{})
	for _, conn := range other.ToArray() {
		keep[conn] = struct{}{}
	}

	set.rw.Lock()
	defer set.rw.Unlock()

	for conn := range set.internal {
		if _, ok := keep[conn]; !ok {
			delete(set.internal, conn)
		}
	}
}

func (set *ConnSet) ToArray() []DirectConn {
	set.rw.RLock()
	defer set.rw.RUnlock()

	res := make([]DirectConn, 0, len(set.internal))
	for key := range set.internal {
		res = append(res, key)
	}
	return res
}

func (set *ConnSet) Size() int {
	set.rw.RLock()
	defer set.rw.RUnlock()

	return len(set.internal)
}

// Intersection 返回两个集合的交集，不修改原集合
func (set *ConnSet) Intersection(set2 *ConnSet) *ConnSet {
	result := set.Clone()
	result.RetainAll(set2)
	return result
}

func (set *ConnSet) String() string {
	strList := make([]string, 0)
	for _, conn := range set.ToArray() {
		strList = append(strList, conn.String())
	}
	return strings.Join(strList, ",")
}

func (set *ConnSet) Clone() *ConnSet {
	result := NewConnSet()
	result.AddAll(set.ToArray())
	return result
}
