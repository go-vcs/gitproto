package receivepack

import (
	"fmt"
	"io"
	"strings"

	"github.com/go-vcs/gitproto/pktline"
)

// AdvertisedCaps is the capability list a server built on this package
// advertises: exactly what Parse accepts and what WriteReport implements.
const AdvertisedCaps = "report-status report-status-v2 delete-refs side-band-64k quiet atomic ofs-delta push-options object-format=sha1"

// AdvRef is one advertised ref.
type AdvRef struct {
	Name, ID string
}

// Advertise writes the version-0 ref advertisement of receive-pack
// (gitprotocol-pack(5), "Reference Discovery"): the first line carries the
// capabilities after a NUL, an empty repository advertises
// "capabilities^{}" with the zero id, and a flush-pkt ends the list. agent is
// appended to the capabilities when non-empty. The "# service=" preamble of
// smart HTTP is the caller's.
func Advertise(w io.Writer, refs []AdvRef, agent string) error {
	pw := pktline.NewWriter(w)
	caps := AdvertisedCaps
	if agent != "" {
		for i := 0; i < len(agent); i++ {
			if agent[i] <= 32 || agent[i] >= 127 {
				return fmt.Errorf("receivepack: invalid agent %q", agent)
			}
		}
		caps += " agent=" + agent
	}
	if len(refs) == 0 {
		refs = []AdvRef{{Name: "capabilities^{}", ID: ZeroID}}
	}
	for i, r := range refs {
		if !validID(r.ID) || strings.ContainsAny(r.Name, "\x00\n") {
			return fmt.Errorf("receivepack: invalid advertised ref %q", r.Name)
		}
		line := r.ID + " " + r.Name
		if i == 0 {
			line += "\x00" + caps
		}
		if err := pw.Text(line); err != nil {
			return err
		}
	}
	return pw.Flush()
}
