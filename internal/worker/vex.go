package worker

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

type vexDocument struct {
	Statements []struct {
		Vulnerability struct {
			Name string `json:"name"`
		} `json:"vulnerability"`
		Status   string `json:"status"`
		Products []struct {
			Subcomponents []struct {
				ID string `json:"@id"`
			} `json:"subcomponents"`
		} `json:"products"`
	} `json:"statements"`
}

// VEXFixed returns vulnerability/package keys an OpenVEX document marks as fixed. No document marks nothing.
func VEXFixed(raw []byte) (map[string]bool, error) {
	fixed := map[string]bool{}
	if len(raw) == 0 {
		return fixed, nil
	}
	var doc vexDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parsing VEX: %w", err)
	}
	for _, s := range doc.Statements {
		if s.Status != "fixed" {
			continue
		}
		for _, p := range s.Products {
			for _, sc := range p.Subcomponents {
				fixed[s.Vulnerability.Name+"/"+PurlName(sc.ID)] = true
			}
		}
	}
	return fixed, nil
}

// PurlName returns the package name from a package URL such as pkg:apk/alpine/busybox@1.36.1-r5?arch=x86_64.
func PurlName(purl string) string {
	if i := strings.IndexAny(purl, "@?#"); i >= 0 {
		purl = purl[:i]
	}
	return path.Base(purl)
}
