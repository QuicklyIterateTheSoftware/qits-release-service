package pglock

import "context"

// Break closes the locker's connection under it, as a dropped network does.
func Break(l *Locker) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != nil {
		_ = l.conn.Conn().Close(context.Background())
	}
}
