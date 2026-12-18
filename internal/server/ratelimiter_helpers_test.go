package server

// tryBeginAuth takes the limiter lock around the production reservation path.
func (rl *RateLimiter) tryBeginAuth(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.tryBeginAuthLocked(ip)
}

// finishAuth takes the limiter lock around the production release path.
func (rl *RateLimiter) finishAuth(ip string, success bool) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.finishAuthLocked(ip, success)
}
