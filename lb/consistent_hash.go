package main

import (
	"crypto/sha256"
	"encoding/binary"
	"net"
	"net/http"
	"sort"
	"strconv"
)

// ConsistentHash sends the same key (a client IP, a user header) to the same
// backend, and when a backend joins or leaves, only about 1/N of the keys move.
//
// Every backend is placed on a ring at many points ("virtual nodes"), so each
// owns many small arcs instead of one big one and the load comes out even.
// A key belongs to the first point at or after its own hash, going clockwise.
type ConsistentHash struct {
	ring []ringPoint // sorted by hash
	key  func(*http.Request) string
}

type ringPoint struct {
	hash uint64
	b    *Backend
}

// NewConsistentHash builds the ring. More replicas means a more even spread
// and a bigger ring; 100 to 200 is typical.
func NewConsistentHash(backends []*Backend, replicas int, key func(*http.Request) string) *ConsistentHash {
	c := &ConsistentHash{key: key, ring: make([]ringPoint, 0, len(backends)*replicas)}
	for _, b := range backends {
		for i := range replicas {
			c.ring = append(c.ring, ringPoint{hash64(b.URL.Host + "#" + strconv.Itoa(i)), b})
		}
	}
	sort.Slice(c.ring, func(i, j int) bool { return c.ring[i].hash < c.ring[j].hash })
	return c
}

func (c *ConsistentHash) Pick(r *http.Request) *Backend {
	return c.get(c.key(r), excluded(r))
}

// Get returns the backend that owns key. If that backend is down, it walks
// clockwise to the next alive one, so only the dead backend's keys move.
func (c *ConsistentHash) Get(key string) *Backend {
	return c.get(key, nil)
}

// get is Get, but also steps past skip: the backend a retried request has just
// failed on, which must not be tried again.
func (c *ConsistentHash) get(key string, skip *Backend) *Backend {
	h := hash64(key)
	start := sort.Search(len(c.ring), func(i int) bool { return c.ring[i].hash >= h })
	for i := range len(c.ring) {
		if p := c.ring[(start+i)%len(c.ring)]; p.b != skip && p.b.usable() {
			return p.b
		}
	}
	return nil
}

// hash64 is the first 8 bytes of SHA-256. It is not the fastest hash, but it
// spreads points evenly and gives the same answer in every process, which
// matters once two balancers must agree on where a key goes.
func hash64(s string) uint64 {
	sum := sha256.Sum256([]byte(s))
	return binary.BigEndian.Uint64(sum[:8])
}

// KeyByClientIP hashes on the caller's IP address, without the port.
func KeyByClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// KeyByHeader hashes on one request header, for example "X-User-ID".
func KeyByHeader(name string) func(*http.Request) string {
	return func(r *http.Request) string { return r.Header.Get(name) }
}
