package gar

import (
	"archive/zip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

const (
	regionGUID = "00000000-0000-0000-0000-000000000072"
	cityGUID   = "00000000-0000-0000-0000-000000000002"
	streetGUID = "00000000-0000-0000-0000-000000000003"
	houseGUID  = "00000000-0000-0000-0000-000000000004"
)

func TestImportAndSearch(t *testing.T) {
	dsn := os.Getenv("PG_GAR_TEST_DSN")
	if dsn == "" {
		t.Skip("set PG_GAR_TEST_DSN to a PostgreSQL connection with permission to create a test database")
	}
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(dsn)
	check(t, err)
	admin, err := pgx.ConnectConfig(ctx, cfg)
	check(t, err)
	defer admin.Close(ctx)
	cfg.Database = fmt.Sprintf("pg_gar_test_%d", os.Getpid())
	check(t, CreateDatabase(ctx, cfg))
	defer func() {
		_, err := admin.Exec(ctx, "DROP DATABASE "+pgx.Identifier{cfg.Database}.Sanitize()+" WITH (FORCE)")
		check(t, err)
	}()

	conn, err := pgx.ConnectConfig(ctx, cfg)
	check(t, err)
	defer conn.Close(ctx)
	check(t, Lock(ctx, conn))

	other, err := pgx.ConnectConfig(ctx, cfg)
	check(t, err)
	if Lock(ctx, other) == nil {
		t.Fatal("accepted a second import lock")
	}
	check(t, other.Close(ctx))

	check(t, Migrate(ctx, conn))
	check(t, Migrate(ctx, conn))

	regions := []string{"72", "86"}
	snapshot := writeZIP(t, snapshotFiles(false))
	check(t, Apply(ctx, conn, Import{Release: 20261120, Regions: regions, Archive: snapshot}))
	assertScalar(t, conn, "SELECT count(*) FROM gar.object_version WHERE region = '50'", "0")
	assertScalar(t, conn, "SELECT count(*) FROM gar.search_entry WHERE region = '86'", "2")
	assertScalar(t, conn, "SELECT count(*) FROM gar.import_log", "1")

	reader := fmt.Sprintf("gar_fixture_reader_%d", os.Getpid())
	role := pgx.Identifier{reader}.Sanitize()
	_, err = conn.Exec(ctx, "CREATE ROLE "+role)
	check(t, err)
	defer func() {
		_, err := conn.Exec(ctx, "DROP OWNED BY "+role)
		check(t, err)
		_, err = conn.Exec(ctx, "DROP ROLE "+role)
		check(t, err)
	}()
	check(t, GrantReader(ctx, conn, reader))
	_, err = conn.Exec(ctx, "SET ROLE "+role)
	check(t, err)
	assertScalar(t, conn, "SELECT count(*) FROM gar.find_address('%тюмень%лесная%', 2)", "2")
	assertScalar(t, conn, "SELECT search_name FROM gar.find_address('%тюмень%лесная%', 1)", "Тюменская, г Тюмень, ул Лесная")
	assertScalar(t, conn, "SELECT search_name FROM gar.find_address('%тюмень%лесная%12%', 10)", "Тюменская, г Тюмень, ул Лесная, дом 12 стр А к 2")
	assertScalar(t, conn, "SELECT house_struc->>'aoguid' FROM gar.find_address('%стр А%', 10)", streetGUID)
	assertScalar(t, conn, "SELECT house_struc->>'buildnum' FROM gar.find_address('%стр А%', 10)", "2")
	assertScalar(t, conn, "SELECT house_struc->>'strucnum' FROM gar.find_address('%к 2%', 10)", "А")
	assertScalar(t, conn, "SELECT (addr_strucs->2->>'aolevel') FROM gar.find_address('%лесная%', 1)", "8")
	assertScalar(t, conn, "SELECT addr_strucs->2->>'aoguid' FROM gar.address_by_guid('"+streetGUID+"')", streetGUID)
	assertScalar(t, conn, "SELECT object_guid FROM gar.address_by_guid('"+houseGUID+"', 'mun')", houseGUID)
	assertScalar(t, conn, "SELECT search_name FROM gar.find_address('%лесная%12%', 1, '72', 'mun')", "Тюменская, г Тюмень, ул Лесная, дом 12 стр А к 2")
	_, err = conn.Exec(ctx, "RESET ROLE")
	check(t, err)

	delta := writeZIP(t, deltaFiles())
	if Apply(ctx, conn, Import{Release: 20261126, From: 20261120, Regions: regions, Archive: delta}) == nil {
		t.Fatal("accepted a delta whose version.txt disagrees with the requested release")
	}
	if Apply(ctx, conn, Import{Release: 20261127, From: 20261121, Regions: regions, Archive: delta}) == nil {
		t.Fatal("accepted a delta with the wrong predecessor")
	}
	check(t, Apply(ctx, conn, Import{Release: 20261127, From: 20261120, Regions: regions, Archive: delta}))
	check(t, Apply(ctx, conn, Import{Release: 20261127, From: 20261120, Regions: regions, Archive: delta}))
	assertScalar(t, conn, "SELECT count(*) FROM gar.import_log", "2")
	assertScalar(t, conn, "SELECT count(*) FROM gar.find_address('%лесная%', 10)", "0")
	assertScalar(t, conn, "SELECT count(*) FROM gar.find_address('%новая%12%', 10)", "1")
	assertScalar(t, conn, "SELECT count(*) FROM gar.find_address('%новая%99%', 10)", "0")
	assertScalar(t, conn, "SELECT search_name FROM gar.find_address('%новая%12%', 10)", "Тюменская, г Новый, ул Новая, дом 12 стр А к 2")
	assertScalar(t, conn, "SELECT search_name FROM gar.find_address('%новая%12%', 1, '72', 'mun')", "Тюменская, г Тюмень, ул Новая, дом 12 стр А к 2")

	bad := writeZIP(t, map[string]string{
		"72/AS_ADDR_OBJ_20261201_BAD.XML": "<ADDRESSOBJECTS><OBJECT ID=\"19\"/></ADDRESSOBJECTS>",
	})
	if Apply(ctx, conn, Import{Release: 20261201, From: 20261127, Regions: regions, Archive: bad}) == nil {
		t.Fatal("applied a malformed delta")
	}
	assertScalar(t, conn, "SELECT release FROM gar.state", "20261127")

	_, err = conn.Exec(ctx, "CREATE TEMP TABLE delta_result AS SELECT * FROM gar.search_entry")
	check(t, err)
	check(t, Apply(ctx, conn, Import{Release: 20261128, Regions: regions, Archive: writeZIP(t, snapshotFiles(true))}))
	assertScalar(t, conn, `
		SELECT count(*) FROM (
			(SELECT * FROM gar.search_entry EXCEPT SELECT * FROM delta_result)
			UNION ALL
			(SELECT * FROM delta_result EXCEPT SELECT * FROM gar.search_entry)
		) differences
	`, "0")

}

func snapshotFiles(afterDelta bool) map[string]string {
	files := map[string]string{
		"AS_ADDR_OBJ_TYPES_20261120_TEST.XML": document("ADDRESSOBJECTTYPES",
			`<ADDRESSOBJECTTYPE ID="1" NAME="Область" SHORTNAME="обл." LEVEL="1" ISACTIVE="true"/>
			<ADDRESSOBJECTTYPE ID="2" NAME="Город" SHORTNAME="г." LEVEL="5" ISACTIVE="true"/>
			<ADDRESSOBJECTTYPE ID="3" NAME="Улица" SHORTNAME="ул." LEVEL="8" ISACTIVE="true"/>`),
		"AS_OBJECT_LEVELS_20261120_TEST.XML": document("OBJECTLEVELS", `<OBJECTLEVEL LEVEL="1" NAME="Субъект РФ" ISACTIVE="1"/>`),
		"AS_HOUSE_TYPES_20261120_TEST.XML":   document("HOUSETYPES", `<HOUSETYPE ID="2" NAME="Дом" SHORTNAME="дом" ISACTIVE="true"/>`),
		"AS_ADDHOUSE_TYPES_20261120_TEST.XML": document("HOUSETYPES",
			`<HOUSETYPE ID="1" NAME="Корпус" SHORTNAME="к." ISACTIVE="1"/>
			<HOUSETYPE ID="2" NAME="Строение" SHORTNAME="стр." ISACTIVE="1"/>`),
		"72/AS_ADDR_OBJ_20261120_TEST.XML": document("ADDRESSOBJECTS",
			address(1, 1, regionGUID, 1, "Тюменская", "обл.", 1, "1", "")+
				address(2, 2, cityGUID, 2, "Тюмень", "г.", 5, "1", "")+
				address(5, 5, "00000000-0000-0000-0000-000000000005", 5, "Новый", "г", 5, "1", "")),
		"72/AS_ADM_HIERARCHY_20261120_TEST.XML": document("ITEMS", hierarchy(1, 1, 0, 1, "")+hierarchy(2, 2, 1, 2, "")+hierarchy(5, 5, 1, 5, "")+hierarchy(4, 4, 3, 4, "")+hierarchy(6, 6, 3, 6, "")),
		"72/AS_MUN_HIERARCHY_20261120_TEST.XML": document("ITEMS", hierarchy(1, 1, 0, 1, "")+hierarchy(2, 2, 1, 2, "")+hierarchy(3, 3, 2, 3, "")+hierarchy(4, 4, 3, 4, "")+hierarchy(6, 6, 3, 6, "")),
		"72/AS_HOUSES_20261120_TEST.XML": document("HOUSES",
			`<HOUSE ID="1" OBJECTID="4" OBJECTGUID="`+houseGUID+`" CHANGEID="4" HOUSENUM="12" HOUSETYPE="2"
				ADDTYPE1="2" ADDNUM1="А" ADDTYPE2="1" ADDNUM2="2" ISACTUAL="1" ISACTIVE="1"/>`),
		"86/AS_ADDR_OBJ_20261120_TEST.XML":      document("ADDRESSOBJECTS", address(86, 86, "00000000-0000-0000-0000-000000000086", 86, "Югра", "ао", 1, "1", "")),
		"86/AS_ADM_HIERARCHY_20261120_TEST.XML": document("ITEMS", hierarchy(86, 86, 0, 86, "")),
		"86/AS_MUN_HIERARCHY_20261120_TEST.XML": document("ITEMS", hierarchy(86, 86, 0, 86, "")),
		"86/AS_HOUSES_20261120_TEST.XML":        document("HOUSES", ""),
		"50/AS_ADDR_OBJ_20261120_TEST.XML":      "malformed unselected file",
	}
	appendXML := func(file, root, content string) {
		files[file] = strings.Replace(files[file], "</"+root+">", content+"</"+root+">", 1)
	}
	if afterDelta {
		appendXML("72/AS_ADDR_OBJ_20261120_TEST.XML", "ADDRESSOBJECTS", address(9, 3, streetGUID, 9, "Новая", "ул.", 8, "1", `PREVID="3"`))
		appendXML("72/AS_ADM_HIERARCHY_20261120_TEST.XML", "ITEMS", hierarchy(9, 3, 5, 9, `PREVID="3"`))
	} else {
		appendXML("72/AS_ADDR_OBJ_20261120_TEST.XML", "ADDRESSOBJECTS", address(3, 3, streetGUID, 3, "Лесная", "ул.", 8, "1", ""))
		appendXML("72/AS_ADM_HIERARCHY_20261120_TEST.XML", "ITEMS", hierarchy(3, 3, 2, 3, ""))
		appendXML("72/AS_HOUSES_20261120_TEST.XML", "HOUSES",
			`<HOUSE ID="6" OBJECTID="6" OBJECTGUID="00000000-0000-0000-0000-000000000006" CHANGEID="6" HOUSENUM="99" ISACTUAL="1" ISACTIVE="1"/>`)
	}
	return files
}

func deltaFiles() map[string]string {
	return map[string]string{
		"version.txt":                           "2026.11.27\nv.313",
		"72/AS_ADDR_OBJ_20261127_TEST.XML":      document("ADDRESSOBJECTS", address(9, 3, streetGUID, 9, "Новая", "ул.", 8, "1", `PREVID="3"`)),
		"72/AS_ADM_HIERARCHY_20261127_TEST.XML": document("ITEMS", hierarchy(9, 3, 5, 9, `PREVID="3"`)),
		"72/AS_HOUSES_20261127_TEST.XML": document("HOUSES",
			`<HOUSE ID="10" OBJECTID="6" OBJECTGUID="00000000-0000-0000-0000-000000000006" CHANGEID="10" HOUSENUM="99" ISACTUAL="1" ISACTIVE="0" PREVID="6"/>`),
	}
}

func address(id, object int, guid string, change int, name, typename string, level int, active, extra string) string {
	return fmt.Sprintf(`<OBJECT ID="%d" OBJECTID="%d" OBJECTGUID="%s" CHANGEID="%d" NAME="%s" TYPENAME="%s" LEVEL="%d" ISACTUAL="1" ISACTIVE="%s" %s/>`,
		id, object, guid, change, name, typename, level, active, extra)
}

func hierarchy(id, object, parent, change int, extra string) string {
	return fmt.Sprintf(`<ITEM ID="%d" OBJECTID="%d" PARENTOBJID="%d" CHANGEID="%d" ISACTIVE="1" %s/>`, id, object, parent, change, extra)
}

func document(root, content string) string {
	return `<?xml version="1.0" encoding="utf-8"?>` + "<" + root + ">" + content + "</" + root + ">"
}

func writeZIP(t *testing.T, files map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gar.zip")
	file, err := os.Create(path)
	check(t, err)
	archive := zip.NewWriter(file)
	for name, contents := range files {
		entry, err := archive.Create(name)
		check(t, err)
		_, err = entry.Write([]byte(contents))
		check(t, err)
	}
	check(t, archive.Close())
	check(t, file.Close())
	return path
}

func assertScalar(t *testing.T, conn *pgx.Conn, query, want string) {
	t.Helper()
	var got string
	err := conn.QueryRow(context.Background(), "SELECT ("+query+")::text").Scan(&got)
	check(t, err)
	if got != want {
		t.Fatalf("%s: got %q, want %q", query, got, want)
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
