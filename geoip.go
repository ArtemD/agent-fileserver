package main

import (
	"errors"
	"net/netip"
	"os"
	"syscall"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
)

// Country lookup in a local DB-IP Lite database. The updater
// (geoip_update.go) writes the file and the service (geoip_reader.go) reads
// it; both accept only what parseCountryDB accepts.

const (
	countryDBType     = "DBIP-Country-Lite"
	countryDBDir      = "/geoip"
	countryDBName     = "country.mmdb"
	countryDBMaxBytes = 32 << 20
)

var errCountryDB = errors.New("not a valid DB-IP Lite country database")

// countryDB is immutable. It is never closed: its reader is plain memory, and
// a request may still use one that has been replaced.
type countryDB struct {
	reader *maxminddb.Reader
	built  time.Time // UTC
}

// openCountryFile opens only a regular file; anything else is errCountryDB. A
// link or a FIFO in its place neither leads elsewhere nor blocks.
func openCountryFile(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errCountryDB
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// parseCountryDB keeps data; the caller must not change it afterwards. The
// checks find damage. They do not prove who made the file.
func parseCountryDB(data []byte) (*countryDB, error) {
	if len(data) > countryDBMaxBytes {
		return nil, errCountryDB
	}
	r, err := maxminddb.OpenBytes(data)
	if err != nil || r.Metadata.DatabaseType != countryDBType || r.Metadata.IPVersion != 6 || r.Verify() != nil {
		return nil, errCountryDB
	}
	built := time.Unix(int64(r.Metadata.BuildEpoch), 0).UTC()
	if built.Year() < 2000 || built.Year() > 9999 {
		return nil, errCountryDB
	}
	return &countryDB{reader: r, built: built}, nil
}

// country is empty when the address is not in the database or has no country.
func (d *countryDB) country(ip netip.Addr) string {
	if !ip.IsValid() {
		return ""
	}
	var code string
	if d.reader.Lookup(ip.Unmap().WithZone("")).DecodePath(&code, "country", "iso_code") != nil {
		return ""
	}
	// ZZ is DB-IP's unknown. countryCode must keep accepting it, because it also
	// validates stored records.
	if !countryCode(code) || code == "ZZ" {
		return ""
	}
	return code
}
