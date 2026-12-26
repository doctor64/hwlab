// Command hwlab-plugin-cc2531 serves the TI CC2531 IEEE 802.15.4 sniffer plugin
// over the hwlab plugin protocol.
package main

import (
	"github.com/faronov/hwlab/pkg/pluginsdk"
	"github.com/faronov/hwlab/plugins/cc2531"
)

func main() { pluginsdk.Main(cc2531.New()) }
