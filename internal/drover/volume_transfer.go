package drover

import (
	"context"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"

	"g5d.dev/drover/internal"
)

func opVolumeSend(n nodeCtx, p sendParams) (string, error) {
	v, err := n.volume(p.Volume)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(v.Mountpoint)
	if err != nil {
		return "", err
	}
	defer root.Close()
	nc, err := dialNode(n.ctx, p.To)
	if err != nil {
		return "", err
	}
	defer nc.c.Close()
	stop := context.AfterFunc(n.ctx, func() { nc.c.Close() })
	defer stop()
	if _, err = nc.call("volume.receive.v2", p); err != nil {
		return "", err
	}
	dec, err := internal.VolumeStream(nc.dec, nc.r)
	if err != nil {
		return "", err
	}
	return internal.SendVolume(root, p.Live, dec, gob.NewEncoder(nc.c))
}

func serveReceive(n nodeCtx, c net.Conn, dec *json.Decoder, enc *json.Encoder, raw json.RawMessage) {
	var p sendParams
	err := json.Unmarshal(raw, &p)
	var v volumeInfo
	if err == nil {
		v, err = n.volume(p.Volume)
	}
	if err == nil && (p.Transaction == "" || v.Labels[transactionLabel] != p.Transaction) {
		err = fmt.Errorf("destination volume %s belongs to another transaction", p.Volume)
	}
	var root *os.Root
	var lock *os.File
	if err == nil {
		root, lock, err = lockVolumeRoot(n.ctx, v.Mountpoint)
	}
	if err != nil {
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	defer lock.Close()
	defer root.Close()
	if enc.Encode(nodeReply{}) != nil {
		return
	}
	stop := context.AfterFunc(n.ctx, func() { c.Close() })
	defer stop()
	out := gob.NewEncoder(c)
	in, err := internal.VolumeStream(dec, c)
	var diff string
	if err == nil {
		diff, err = internal.ReceiveVolume(root, internal.VolumeOptions{Live: p.Live, Verify: p.Verify}, in, out)
	}
	if err == nil && !p.Live && !p.Verify {
		err = unix.Syncfs(int(lock.Fd()))
	}
	result := internal.VolumeRequest{Done: true, Difference: diff}
	if err != nil {
		result.Error = err.Error()
	}
	out.Encode(result)
}
