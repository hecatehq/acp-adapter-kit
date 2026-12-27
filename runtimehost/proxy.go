package runtimehost

import (
	"context"
	"io"

	"github.com/hecatehq/acp-adapter-kit/acp"
	"github.com/hecatehq/acp-adapter-kit/runtimeproc"
)

// ServeProtocolProxy launches an explicitly selected ACP peer on initialize.
// The child negotiates its own version and capabilities directly with the
// client. Its environment follows the same launch policy as the v1 host.
func ServeProtocolProxy(ctx context.Context, launch runtimeproc.LaunchSpec, input io.Reader, output io.Writer) error {
	return acp.ServeProtocolProxy(ctx, input, output, func(ctx context.Context) (acp.ProtocolPeer, error) {
		p, err := runtimeproc.NewDefaultLauncher().Launch(ctx, launch)
		if err != nil {
			return nil, err
		}
		return &proxyRuntime{p}, nil
	})
}

type proxyRuntime struct{ *runtimeproc.Process }

func (p *proxyRuntime) Read(b []byte) (int, error)  { return p.Stdout.Read(b) }
func (p *proxyRuntime) Write(b []byte) (int, error) { return p.Stdin.Write(b) }
func (p *proxyRuntime) CloseWrite() error           { return p.Stdin.Close() }
func (p *proxyRuntime) Close() error {
	_ = p.Kill()
	_ = p.Stdin.Close()
	_ = p.Stdout.Close()
	return p.Wait()
}
