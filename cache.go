package main

import (
	"container/list"
	"fmt"
	"sync"
)

const BlockSize int64 = 128 * 1024 // 128 KiB aligned blocks

type blockEntry struct {
	key         string
	data        []byte
	total       int64
	contentType string
}

// BlockCache is a bounded LRU cache keyed by (fileKey, blockIndex),
// plus tracks known file lengths so read-ahead prefetching never asks past EOF.
type BlockCache struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	ll       *list.List
	items    map[string]*list.Element
	totals   map[string]int64
	hits     int64
	misses   int64
}

func NewBlockCache(maxBytes int64) *BlockCache {
	return &BlockCache{
		maxBytes: maxBytes,
		ll:       list.New(),
		items:    make(map[string]*list.Element),
		totals:   make(map[string]int64),
	}
}

func blockKey(fileKey string, blockIdx int64) string {
	return fmt.Sprintf("%s#%d", fileKey, blockIdx)
}

func (c *BlockCache) GetBlock(fileKey string, blockIdx int64) ([]byte, int64, string, bool) {
	if c.maxBytes <= 0 {
		return nil, 0, "", false
	}
	key := blockKey(fileKey, blockIdx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.ll.MoveToFront(elem)
		c.hits++
		ent := elem.Value.(*blockEntry)
		return ent.data, ent.total, ent.contentType, true
	}
	c.misses++
	return nil, 0, "", false
}

func (c *BlockCache) HasBlock(fileKey string, blockIdx int64) bool {
	if c.maxBytes <= 0 {
		return false
	}
	c.mu.Lock()
	_, ok := c.items[blockKey(fileKey, blockIdx)]
	c.mu.Unlock()
	return ok
}

func (c *BlockCache) PutBlock(fileKey string, blockIdx int64, data []byte, total int64, contentType string) {
	if c.maxBytes <= 0 || len(data) == 0 {
		return
	}
	key := blockKey(fileKey, blockIdx)
	cp := make([]byte, len(data))
	copy(cp, data)

	c.mu.Lock()
	defer c.mu.Unlock()
	if total > 0 {
		if len(c.totals) > 512 {
			c.totals = make(map[string]int64)
		}
		c.totals[fileKey] = total
	}
	if elem, ok := c.items[key]; ok {
		c.ll.MoveToFront(elem)
		old := elem.Value.(*blockEntry)
		c.curBytes -= int64(len(old.data))
		old.data = cp
		old.total = total
		old.contentType = contentType
		c.curBytes += int64(len(cp))
	} else {
		elem := c.ll.PushFront(&blockEntry{
			key:         key,
			data:        cp,
			total:       total,
			contentType: contentType,
		})
		c.items[key] = elem
		c.curBytes += int64(len(cp))
	}
	for c.curBytes > c.maxBytes && c.ll.Len() > 0 {
		back := c.ll.Back()
		ent := back.Value.(*blockEntry)
		c.curBytes -= int64(len(ent.data))
		delete(c.items, ent.key)
		c.ll.Remove(back)
	}
}

func (c *BlockCache) FileTotal(fileKey string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totals[fileKey]
}

func (c *BlockCache) Stats() (usedMB float64, hits, misses int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return float64(c.curBytes) / 1024 / 1024, c.hits, c.misses
}
