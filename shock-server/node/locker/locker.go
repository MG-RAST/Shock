package locker

import (
	"bytes"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/MG-RAST/Shock/shock-server/logger"
)

var (
	NodeLockMgr  = NewNodeLocker()
	FileLockMgr  = NewFileLocker()
	IndexLockMgr = NewIndexLocker()
	lockDebug    = false
)

// NodeLocker prevents a process from loading node from mongo while another process is update the same node
func NewNodeLocker() *NodeLocker {
	return &NodeLocker{
		nodes: make(map[string]*NodeLock),
	}
}

type NodeLocker struct {
	nodes map[string]*NodeLock
	sync.Mutex
}

// FileLocker prevents a node file from being downloaded while locked
func NewFileLocker() *FileLocker {
	return &FileLocker{
		nodes: make(map[string]*LockInfo),
	}
}

type FileLocker struct {
	nodes map[string]*LockInfo
	sync.Mutex
}

// IndexLocker prevents a node file from being downloaded using the locked index
func NewIndexLocker() *IndexLocker {
	return &IndexLocker{
		nodes: make(map[string]map[string]*LockInfo),
	}
}

type IndexLocker struct {
	nodes map[string]map[string]*LockInfo
	sync.Mutex
}

func NewLockInfo() *LockInfo {
	return &LockInfo{CreatedOn: time.Now()}
}

type LockInfo struct {
	CreatedOn time.Time `bson:"-" json:"created_on"`
	Error     string    `bson:"-" json:"error"`
}

// ############## NodeLocker ##############

func NewNodeLock(id string) (n *NodeLock) {
	if lockDebug {
		fmt.Printf("locker.NewNodeLock gid=%d node=%s\n", getGID(), id)
	}
	n = &NodeLock{
		Id:        id,
		IsLocked:  false,
		Updated:   time.Now(),
		writeLock: make(chan int, 1),
	}
	n.writeLock <- 1 // Put the initial value into the channel
	return
}

type NodeLock struct {
	Id        string    `bson:"-" json:"id"`
	IsLocked  bool      `bson:"-" json:"locked"`
	Updated   time.Time `bson:"-" json:"updated_on"`
	writeLock chan int
	// waiters counts the LockNode calls that hold a reference to this lock
	// but have not got it yet; the entry is not dropped while it is non-zero.
	waiters int
}

// lock waits for the ticket of n; the caller sets IsLocked under the
// NodeLocker mutex.
func (n *NodeLock) lock() (err error) {
	if lockDebug {
		fmt.Printf("start NodeLock.lock gid=%d node=%s\n", getGID(), n.Id)
	}
	select {
	case <-n.writeLock: // Grab the ticket - here is where we wait
	case <-time.After(time.Minute * 30):
		err = fmt.Errorf("Timeout!! Waited 30 mins on lock for node %s", n.Id)
		return
	}
	if lockDebug {
		fmt.Printf("end NodeLock.lock gid=%d node=%s\n", getGID(), n.Id)
	}
	return
}

func (n *NodeLock) unlock() {
	if lockDebug {
		fmt.Printf("start NodeLock.unlock gid=%d node=%s\n", getGID(), n.Id)
	}
	// Release the ticket. A lock that is free already keeps its ticket and
	// its state; waiting here would block the whole lock manager.
	select {
	case n.writeLock <- 1:
		n.IsLocked = false
		n.Updated = time.Now()
	default:
		if logger.Log != nil {
			logger.Errorf("(NodeLock) unlock of node %s that is not locked", n.Id)
		}
	}
	if lockDebug {
		fmt.Printf("end NodeLock.unlock gid=%d node=%s\n", getGID(), n.Id)
	}
}

// get returns the lock of id, creating it if missing; l must be locked.
func (l *NodeLocker) get(id string) *NodeLock {
	n, ok := l.nodes[id]
	if !ok { // may happen if shock restarted
		n = NewNodeLock(id)
		l.nodes[id] = n
	}
	return n
}

// LockNode waits for the lock of id. While it waits, the entry of id stays
// in the map (Remove and RemoveOld skip it), so that a later LockNode of id
// waits for the same lock instead of creating a new one.
func (l *NodeLocker) LockNode(id string) (err error) {
	l.Lock()
	n := l.get(id)
	n.waiters++
	l.Unlock()
	err = n.lock() // here is where we wait
	l.Lock()
	n.waiters--
	if err == nil {
		n.IsLocked = true
		n.Updated = time.Now()
	}
	l.Unlock()
	return
}

// TryLockNode takes the lock of id if it is free and reports whether it did;
// it never waits.
func (l *NodeLocker) TryLockNode(id string) bool {
	l.Lock()
	defer l.Unlock()
	n := l.get(id)
	select {
	case <-n.writeLock:
		n.IsLocked = true
		n.Updated = time.Now()
		return true
	default:
		return false
	}
}

func (l *NodeLocker) UnlockNode(id string) {
	l.Lock()
	defer l.Unlock()
	if _, ok := l.nodes[id]; ok {
		l.nodes[id].unlock()
	}
}

// copyOf returns a copy of the exported fields of n; l must be locked.
func (n *NodeLock) copyOf() *NodeLock {
	return &NodeLock{Id: n.Id, IsLocked: n.IsLocked, Updated: n.Updated}
}

// GetLocked returns copies, made under the mutex, of the locks that are held.
func (l *NodeLocker) GetLocked() (nodes []*NodeLock) {
	l.Lock()
	defer l.Unlock()
	for _, n := range l.nodes {
		if n.IsLocked {
			nodes = append(nodes, n.copyOf())
		}
	}
	return
}

func (l *NodeLocker) GetAll() (nodes []*NodeLock) {
	l.Lock()
	defer l.Unlock()
	for _, n := range l.nodes {
		nodes = append(nodes, n)
	}
	return
}

func (l *NodeLocker) Add(id string) {
	// add if missing, may happen if shock restarted
	l.Lock()
	defer l.Unlock()
	l.get(id)
}

// Remove drops the entry of id unless its lock is held or waited for.
func (l *NodeLocker) Remove(id string) {
	l.Lock()
	defer l.Unlock()
	if n, ok := l.nodes[id]; ok && !n.IsLocked && n.waiters == 0 {
		delete(l.nodes, id)
	}
}

func (l *NodeLocker) RemoveOld(hours int) {
	l.Lock()
	defer l.Unlock()
	currTime := time.Now()
	expireTime := currTime.Add(time.Duration(hours*-1) * time.Hour)
	for id, n := range l.nodes {
		if (!n.IsLocked) && n.waiters == 0 && n.Updated.Before(expireTime) {
			delete(l.nodes, id)
		}
	}
}

// ############## FileLocker ##############

// GetAll returns a copy of the file locks, made under the mutex, so that it
// can be read (encoded) while locks are added, changed or removed.
func (f *FileLocker) GetAll() map[string]*LockInfo {
	f.Lock()
	defer f.Unlock()
	all := make(map[string]*LockInfo, len(f.nodes))
	for id, info := range f.nodes {
		c := *info
		all[id] = &c
	}
	return all
}

// Get returns a copy, made under the mutex, of the file lock of id, or nil.
func (f *FileLocker) Get(id string) *LockInfo {
	f.Lock()
	defer f.Unlock()
	if info, ok := f.nodes[id]; ok {
		c := *info
		return &c
	}
	return nil
}

// Add sets a new file lock for id and returns a copy of it.
func (f *FileLocker) Add(id string) *LockInfo {
	f.Lock()
	defer f.Unlock()
	f.nodes[id] = NewLockInfo()
	c := *f.nodes[id]
	return &c
}

func (f *FileLocker) Error(id string, err error) {
	if err == nil {
		return
	}
	f.Lock()
	defer f.Unlock()
	if info, ok := f.nodes[id]; ok {
		info.Error = err.Error()
		logger.Errorf("error during asynchronous file processing node=%s: %s", id, err.Error())
	}
}

func (f *FileLocker) Remove(id string) {
	f.Lock()
	defer f.Unlock()
	delete(f.nodes, id)
}

func (f *FileLocker) RemoveOld(hours int) {
	f.Lock()
	defer f.Unlock()
	currTime := time.Now()
	expireTime := currTime.Add(time.Duration(hours*-1) * time.Hour)
	for id, info := range f.nodes {
		if info.CreatedOn.Before(expireTime) {
			logger.Errorf("Removing stale file lock: node=%s", id)
			delete(f.nodes, id)
		}
	}
}

// ############## IndexLocker ##############

// GetAll returns a copy of the index locks, made under the mutex, so that it
// can be read (encoded) while locks are added, changed or removed.
func (i *IndexLocker) GetAll() map[string]map[string]*LockInfo {
	i.Lock()
	defer i.Unlock()
	all := make(map[string]map[string]*LockInfo, len(i.nodes))
	for id, names := range i.nodes {
		all[id] = make(map[string]*LockInfo, len(names))
		for name, info := range names {
			c := *info
			all[id][name] = &c
		}
	}
	return all
}

// Get returns a copy, made under the mutex, of the lock of index name of
// id, or nil.
func (i *IndexLocker) Get(id string, name string) *LockInfo {
	i.Lock()
	defer i.Unlock()
	if names, nok := i.nodes[id]; nok {
		if info, iok := names[name]; iok {
			c := *info
			return &c
		}
	}
	return nil
}

// Add sets a new lock for index name of id and returns a copy of it.
func (i *IndexLocker) Add(id string, name string) *LockInfo {
	i.Lock()
	defer i.Unlock()
	if _, ok := i.nodes[id]; !ok {
		i.nodes[id] = make(map[string]*LockInfo)
	}
	i.nodes[id][name] = NewLockInfo()
	c := *i.nodes[id][name]
	return &c
}

func (i *IndexLocker) Error(id string, name string, err error) {
	if err == nil {
		return
	}
	i.Lock()
	defer i.Unlock()
	if names, nok := i.nodes[id]; nok {
		if info, iok := names[name]; iok {
			info.Error = err.Error()
			logger.Error(fmt.Sprintf("error during asynchronous indexing node=%s, index=%s: %s", id, name, err.Error()))
		}
	}
}

func (i *IndexLocker) Remove(id string, name string) {
	i.Lock()
	defer i.Unlock()
	if names, ok := i.nodes[id]; ok {
		delete(names, name)
		if len(names) == 0 {
			delete(i.nodes, id)
		}
	}
}

func (i *IndexLocker) RemoveOld(hours int) {
	i.Lock()
	defer i.Unlock()
	currTime := time.Now()
	expireTime := currTime.Add(time.Duration(hours*-1) * time.Hour)
	for id, names := range i.nodes {
		for n, info := range names {
			if info.CreatedOn.Before(expireTime) {
				logger.Error(fmt.Sprintf("Removing stale index lock: node=%s, index=%s", id, n))
				delete(names, n)
			}
		}
		if len(names) == 0 {
			delete(i.nodes, id)
		}
	}
}

// hacky function for debugging
func getGID() uint64 {
	b := make([]byte, 64)
	b = b[:runtime.Stack(b, false)]
	b = bytes.TrimPrefix(b, []byte("goroutine "))
	b = b[:bytes.IndexByte(b, ' ')]
	n, _ := strconv.ParseUint(string(b), 10, 64)
	return n
}
