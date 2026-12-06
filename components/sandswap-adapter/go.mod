module github.com/alibaba/opensandbox/sandswap-adapter

go 1.26.11

require github.com/alibaba/opensandbox/internal v0.0.0

require (
	go.uber.org/multierr v1.11.0 // indirect
	go.uber.org/zap v1.27.1 // indirect
	gopkg.in/natefinch/lumberjack.v2 v2.2.1 // indirect
)

replace github.com/alibaba/opensandbox/internal => ../internal
