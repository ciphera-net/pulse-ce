package ipdata

import (
	_ "embed"
	"net"
	"strings"
)

//go:embed cidrs.txt
var cidrData string

type DatacenterDetector struct {
	cidrs []*net.IPNet
}

func NewDatacenterDetector() *DatacenterDetector {
	d := &DatacenterDetector{}
	for _, line := range strings.Split(cidrData, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		_, cidr, err := net.ParseCIDR(line)
		if err != nil {
			continue
		}
		d.cidrs = append(d.cidrs, cidr)
	}
	return d
}

func (d *DatacenterDetector) IsDatacenter(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	for _, cidr := range d.cidrs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

func (d *DatacenterDetector) Count() int {
	return len(d.cidrs)
}
