package churn

// len and namespaces let the tests see the log's size.
func (l *Log) len(ns string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if nl := l.byNS[ns]; nl != nil {
		return len(nl.entries)
	}
	return 0
}

func (l *Log) namespaces() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.byNS)
}
