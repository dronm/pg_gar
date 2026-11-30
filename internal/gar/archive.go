package gar

import (
	"archive/zip"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

type dataset struct {
	prefix   string
	root     string
	row      string
	table    string
	kind     string
	regional bool
}

var datasets = []dataset{
	{"AS_ADDR_OBJ", "ADDRESSOBJECTS", "OBJECT", "object_version", "address", true},
	{"AS_HOUSES", "HOUSES", "HOUSE", "object_version", "house", true},
	{"AS_ADM_HIERARCHY", "ITEMS", "ITEM", "hierarchy_version", "adm", true},
	{"AS_MUN_HIERARCHY", "ITEMS", "ITEM", "hierarchy_version", "mun", true},
	{"AS_ADDR_OBJ_TYPES", "ADDRESSOBJECTTYPES", "ADDRESSOBJECTTYPE", "dictionary", "address", false},
	{"AS_OBJECT_LEVELS", "OBJECTLEVELS", "OBJECTLEVEL", "dictionary", "level", false},
	{"AS_HOUSE_TYPES", "HOUSETYPES", "HOUSETYPE", "dictionary", "house", false},
	{"AS_ADDHOUSE_TYPES", "HOUSETYPES", "HOUSETYPE", "dictionary", "addhouse", false},
}

var tableColumns = map[string][]string{
	"object_version": {
		"kind", "region", "row_id", "object_id", "object_guid", "change_id", "prev_id", "next_id",
		"is_actual", "is_active", "name", "short_type", "level_id", "house_type",
		"add_type1", "add_num1", "add_type2", "add_num2",
	},
	"hierarchy_version": {
		"division", "region", "row_id", "object_id", "parent_id", "change_id", "prev_id", "next_id", "is_active",
	},
	"dictionary": {"kind", "id", "name", "short_name", "level_id", "is_active"},
}

var filePattern = regexp.MustCompile(`^(AS_[A-Z_]+)_[0-9]{8}(_[^/]+)?\.XML$`)
var regionPattern = regexp.MustCompile(`^[0-9]{2}$`)

type archiveEntry struct {
	*zip.File
	dataset
	region string
}

func selectEntries(archive *zip.Reader, regions []string, full bool) ([]archiveEntry, error) {
	selected := make(map[string]bool, len(regions))
	for _, region := range regions {
		selected[region] = true
	}
	var entries []archiveEntry
	hasGARFiles := false
	seen := make(map[string]bool)
	seenFiles := make(map[string]bool)
	for _, file := range archive.File {
		name := strings.ReplaceAll(file.Name, "\\", "/")
		match := filePattern.FindStringSubmatch(strings.ToUpper(path.Base(name)))
		if match == nil || file.FileInfo().IsDir() {
			continue
		}
		region := path.Base(path.Dir(name))
		if !regionPattern.MatchString(region) {
			region = ""
		}
		if region != "" {
			hasGARFiles = true
		}
		for _, ds := range datasets {
			if match[1] != ds.prefix || ds.regional != (region != "") || (ds.regional && !selected[region]) {
				continue
			}
			hasGARFiles = true
			key := region + "/" + strings.ToUpper(path.Base(name))
			if seenFiles[key] {
				return nil, fmt.Errorf("duplicate archive entry %s", file.Name)
			}
			seenFiles[key] = true
			seen[region+"/"+ds.prefix] = true
			entries = append(entries, archiveEntry{File: file, dataset: ds, region: region})
			break
		}
	}
	if !hasGARFiles {
		return nil, errors.New("archive contains no GAR XML files")
	}
	if full {
		for _, ds := range datasets {
			if !ds.regional && !seen["/"+ds.prefix] {
				return nil, fmt.Errorf("full archive is missing %s", ds.prefix)
			}
			for _, region := range regions {
				if ds.regional && !seen[region+"/"+ds.prefix] {
					return nil, fmt.Errorf("full archive is missing %s for region %s", ds.prefix, region)
				}
			}
		}
	}
	return entries, nil
}

func versionEntry(archive *zip.Reader) *zip.File {
	for _, file := range archive.File {
		if strings.EqualFold(path.Base(file.Name), "version.txt") {
			return file
		}
	}
	return nil
}

func verifyVersion(archive *zip.Reader, release int64) error {
	file := versionEntry(archive)
	if file == nil {
		return nil
	}
	const maxLength = 4096
	if file.UncompressedSize64 > maxLength {
		return errors.New("invalid GAR version.txt size")
	}
	reader, err := file.Open()
	if err != nil {
		return err
	}
	defer reader.Close()
	contents, err := io.ReadAll(io.LimitReader(reader, maxLength+1))
	if err != nil {
		return err
	}
	line, _, _ := strings.Cut(strings.TrimPrefix(string(contents), "\ufeff"), "\n")
	date, err := time.Parse("2006.01.02", strings.TrimSpace(line))
	if err != nil {
		return fmt.Errorf("invalid GAR version.txt release %q", line)
	}
	version, _ := strconv.ParseInt(date.Format("20060102"), 10, 64)
	if version != release {
		return fmt.Errorf("GAR ZIP identifies release %d, expected %d", version, release)
	}
	return nil
}

type rows struct {
	ctx      context.Context
	dec      *xml.Decoder
	entry    archiveEntry
	depth    int
	rootSeen bool
	current  []any
	err      error
}

func (r *rows) Next() bool {
	for r.err == nil {
		if err := r.ctx.Err(); err != nil {
			r.err = err
			return false
		}
		token, err := r.dec.Token()
		if errors.Is(err, io.EOF) {
			if !r.rootSeen || r.depth != 0 {
				r.err = errors.New("missing or incomplete XML document")
			}
			return false
		}
		if err != nil {
			r.err = err
			return false
		}
		switch element := token.(type) {
		case xml.StartElement:
			r.depth++
			switch r.depth {
			case 1:
				if r.rootSeen || element.Name.Local != r.entry.root {
					r.err = fmt.Errorf("expected XML root %s, found %s", r.entry.root, element.Name.Local)
				}
				r.rootSeen = true
			case 2:
				if element.Name.Local != r.entry.row {
					r.err = fmt.Errorf("expected XML row %s, found %s", r.entry.row, element.Name.Local)
					return false
				}
				r.current, r.err = decodeRow(r.entry, element.Attr)
				return r.err == nil
			default:
				r.err = fmt.Errorf("unexpected nested element %s", element.Name.Local)
			}
		case xml.EndElement:
			r.depth--
		}
	}
	return false
}

func (r *rows) Values() ([]any, error) { return r.current, r.err }
func (r *rows) Err() error             { return r.err }

type attributes struct {
	values map[string]string
	err    error
}

func (a *attributes) text(key string, required bool) string {
	v := a.values[key]
	if required && v == "" && a.err == nil {
		a.err = fmt.Errorf("missing %s", key)
	}
	return v
}

func (a *attributes) optionalText(key string) any {
	if v := a.values[key]; v != "" {
		return v
	}
	return nil
}

func (a *attributes) integer(key string, bits int, required bool) any {
	v := a.text(key, required)
	if v == "" || a.err != nil {
		return nil
	}
	n, err := strconv.ParseInt(v, 10, bits)
	if err != nil || n < 0 {
		a.err = fmt.Errorf("invalid %s %q", key, v)
		return nil
	}
	if n == 0 && !required {
		return nil
	}
	if bits == 32 {
		return int32(n)
	}
	return n
}

func (a *attributes) flag(key string) bool {
	switch a.text(key, true) {
	case "1", "true":
		return true
	case "0", "false":
		return false
	default:
		if a.err == nil {
			a.err = fmt.Errorf("invalid %s %q", key, a.values[key])
		}
		return false
	}
}

func decodeRow(entry archiveEntry, xmlAttrs []xml.Attr) ([]any, error) {
	a := attributes{values: make(map[string]string, len(xmlAttrs))}
	for _, field := range xmlAttrs {
		a.values[strings.ToUpper(field.Name.Local)] = strings.TrimSpace(field.Value)
	}
	var row []any
	switch entry.table {
	case "object_version":
		var guid pgtype.UUID
		if err := guid.Scan(a.text("OBJECTGUID", true)); err != nil && a.err == nil {
			a.err = fmt.Errorf("invalid OBJECTGUID: %w", err)
		}
		row = []any{
			entry.kind, entry.region, a.integer("ID", 64, true), a.integer("OBJECTID", 64, true),
			guid, a.integer("CHANGEID", 64, true), a.integer("PREVID", 64, false),
			a.integer("NEXTID", 64, false), a.flag("ISACTUAL"), a.flag("ISACTIVE"),
		}
		if entry.kind == "address" {
			row = append(row, a.text("NAME", true), a.text("TYPENAME", true), a.integer("LEVEL", 32, true), nil, nil, nil, nil, nil)
		} else {
			row = append(row, a.text("HOUSENUM", false), nil, nil, a.integer("HOUSETYPE", 32, false),
				a.integer("ADDTYPE1", 32, false), a.optionalText("ADDNUM1"),
				a.integer("ADDTYPE2", 32, false), a.optionalText("ADDNUM2"))
		}
	case "hierarchy_version":
		row = []any{
			entry.kind, entry.region, a.integer("ID", 64, true), a.integer("OBJECTID", 64, true),
			a.integer("PARENTOBJID", 64, false), a.integer("CHANGEID", 64, true),
			a.integer("PREVID", 64, false), a.integer("NEXTID", 64, false), a.flag("ISACTIVE"),
		}
	case "dictionary":
		key := "ID"
		if entry.kind == "level" {
			key = "LEVEL"
		}
		row = []any{
			entry.kind, a.integer(key, 32, true), a.text("NAME", true), a.optionalText("SHORTNAME"),
			a.integer("LEVEL", 32, false), a.flag("ISACTIVE"),
		}
	}
	return row, a.err
}
