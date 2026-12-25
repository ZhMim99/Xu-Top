module github.com/ZhMim99/Xu-One

go 1.27.5

require (
	github.com/emmansun/gmsm v0.45.5
	github.com/google/gopacket v1.1.19
	github.com/juju/ratelimit v1.0.2
	github.com/klauspost/reedsolomon v1.14.2
	github.com/pion/transport/v5 v5.1.6
	github.com/pkg/errors v0.9.1
	github.com/puzpuzpuz/xsync/v4 v4.5.1
	github.com/stretchr/testify v1.12.1
	github.com/xtaci/kcp-go/v5 v5.6.70
	github.com/xtaci/lossyconn v1.1.1
	github.com/xtaci/smux v1.5.63
	github.com/xtaci/xlib-go v1.0.6
	golang.org/x/crypto v0.61.0
	golang.org/x/net v0.64.0
	golang.org/x/sys v0.51.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/klauspost/cpuid/v2 v2.4.2 // indirect
	github.com/tjfoc/gmsm v1.4.1 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/time v0.14.0 // indirect
)

replace github.com/xtaci/kcp-go/v5 => ./third_party/kcp-go
