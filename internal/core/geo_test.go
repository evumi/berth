package core

import (
	"errors"
	"strings"
	"testing"
)

func TestGeoRuleBounds(t *testing.T) {
	for _, p := range []GeoPlatform{
		{Rules: []GeoRule{{Country: "us", Regions: []string{"us"}}}},
		{Rules: []GeoRule{{Country: "US", Regions: []string{"US"}}}},
		{Rules: []GeoRule{{Country: "US", Regions: []string{"us", "us"}}}},
		{Rules: []GeoRule{{Country: "US", Regions: []string{"us"}}, {Country: "US", Regions: []string{"sg"}}}},
		{DefaultNode: strings.Repeat("n", 129)},
	} {
		if !errors.Is(p.Validate(), ErrInvalid) {
			t.Fatal("accepted invalid config", p)
		}
	}
	if err := (GeoPlatform{Rules: []GeoRule{{Country: "US", Regions: []string{"us-west", "sg"}}}}).Validate(); err != nil {
		t.Fatal(err)
	}
}
