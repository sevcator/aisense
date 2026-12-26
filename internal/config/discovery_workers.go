package config

func (c ModelDiscoveryCfg) Workers() int {
	if c.Parallelism <= 0 {
		return 8
	}
	return min(c.Parallelism, 32)
}
