package main

// task is one piece of work. check runs in a container without a network, in a copy
// of the spot's directory with the hidden files put over it.
type task struct {
	name, prompt, setup string
	files, hidden       map[string]string
	checker, check      string // "" is QuickJS
}

const assert = `function eq(a, b, what) { const x = JSON.stringify(a), y = JSON.stringify(b); if (x !== y) { throw new Error(what + ": got " + x + ", want " + y); } }
`

var tasks = []task{
	{
		name:   "js-fix",
		prompt: "The function in range.js is wrong for some inputs. Find out why and fix it. Its comment says what it must do. Keep the file an ES module with the same export.",
		files: map[string]string{"range.js": `// find returns the index of the first element of the sorted array xs that is >= x,
// or xs.length when there is none. It works in logarithmic time.
export function find(xs, x) {
  let lo = 0, hi = xs.length - 1;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (xs[mid] <= x) lo = mid + 1; else hi = mid;
  }
  return lo;
}
`},
		hidden: map[string]string{"t.js": `import { find } from "./range.js";
` + assert + `eq(find([], 1), 0, "empty"); eq(find([1], 2), 1, "past the end"); eq(find([1, 2, 2, 3], 2), 1, "first of equals"); eq(find([1, 3, 5], 4), 2, "between"); eq(find([1, 3, 5], 0), 0, "before"); eq(find([1, 3, 5], 5), 2, "last");
let reads = 0; const big = new Proxy(Array.from({ length: 4096 }, (_, i) => i), { get(t, k) { if (typeof k === "string" && /^\d+$/.test(k)) reads++; return t[k]; } });
eq(find(big, 4000), 4000, "big"); if (reads > 40) throw new Error("not logarithmic: " + reads);
`},
		check: "qjs --module t.js",
	},
	{
		name:   "js-csv",
		prompt: "Write csv.js, an ES module that exports parse(text). It returns the rows of a CSV text as arrays of strings, after RFC 4180: quoted fields may hold commas, line breaks and doubled quotes; lines end with \\n or \\r\\n; a line break at the end adds no row; empty fields are kept. Test it.",
		files:  map[string]string{"README.txt": "The CSV parser goes here.\n"},
		hidden: map[string]string{"t.js": `import { parse } from "./csv.js";
` + assert + `eq(parse("a,b\n1,2\n"), [["a", "b"], ["1", "2"]], "plain"); eq(parse("a,b\r\n1,2"), [["a", "b"], ["1", "2"]], "crlf");
eq(parse('"a,1","say ""hi"""\n'), [["a,1", 'say "hi"']], "quotes"); eq(parse('"two\nlines",x\n'), [["two\nlines", "x"]], "line break inside");
eq(parse("a,,\n,,c\n"), [["a", "", ""], ["", "", "c"]], "empty fields"); eq(parse(""), [], "empty text"); eq(parse('""\n'), [[""]], "an empty quoted field");
`},
		check: "qjs --module t.js",
	},
	{
		name:   "js-lru",
		prompt: "Write lru.js, an ES module that exports class LRU. new LRU(max, ttlMs, now) takes the most entries it holds, how long an entry lives in milliseconds, and a function that returns the time in milliseconds. get(key) returns the value or undefined and makes the entry the most recently used, without making it live longer. set(key, value) stores it, starts its life again and makes it the most recently used. When there are too many, expired entries go first and then the least recently used. size is the number of entries that have not expired. An entry is expired when its age is ttlMs or more.",
		files:  map[string]string{"README.txt": "The cache goes here.\n"},
		hidden: map[string]string{"t.js": `import { LRU } from "./lru.js";
` + assert + `let t = 0; const c = new LRU(2, 100, () => t);
c.set("a", 1); c.set("b", 2); eq(c.get("a"), 1, "a"); c.set("c", 3); eq(c.get("b"), undefined, "b was the oldest"); eq([c.get("a"), c.get("c"), c.size], [1, 3, 2], "the others stay");
t = 50; c.get("a"); t = 100; eq(c.get("a"), undefined, "a get does not prolong"); eq(c.size, 0, "all expired");
const d = new LRU(2, 100, () => t); t = 0; d.set("x", 1); t = 60; d.set("y", 2); d.get("x"); t = 110; d.set("z", 3); eq([d.get("x"), d.get("y"), d.get("z")], [undefined, 2, 3], "expired goes before the least used");
const e = new LRU(2, 100, () => t); t = 0; e.set("x", undefined); eq(e.size, 1, "undefined is a value"); e.set("x", 0); t = 99; eq([e.get("x"), e.size], [0, 1], "set again");
`},
		check: "qjs --module t.js",
	},
	{
		name:   "js-rename",
		prompt: "Rename the exported function getUser to loadUser everywhere in this project, and the file user.js to users.js. Do not change the text the program prints, nor getUserName. The program is main.js and must work as before.",
		files: map[string]string{
			"main.js":       "import { getUser, getUserName } from \"./lib/user.js\";\nimport { greet } from \"./lib/greet.js\";\nconst u = getUser(1);\nconsole.log(greet(1), getUserName(u));\nconsole.log(\"getUser is done\");\n",
			"lib/user.js":   "import { db } from \"./db.js\";\n// getUser finds a user by id.\nexport function getUser(id) { return db[id]; }\nexport const getUserName = u => u.name;\n",
			"lib/greet.js":  "import { getUser as find } from \"./user.js\";\nimport * as users from \"./user.js\";\nexport const greet = id => \"hi \" + find(id).name + \" \" + users.getUser(id).age;\n",
			"lib/db.js":     "export const db = { 1: { name: \"Ann\", age: 41 } };\n",
			"lib/report.js": "import { getUser } from './user.js';\nexport const report = ids => ids.map(getUser).length;\n",
		},
		check: `test ! -e lib/user.js; test -e lib/users.js
test "$(qjs --module main.js)" = "$(printf 'hi Ann 41 Ann\ngetUser is done')"
printf 'import { report } from "./lib/report.js"; import * as u from "./lib/users.js"; if (report([1, 1]) !== 2 || !u.loadUser || u.getUser || !u.getUserName) throw new Error("exports");' > t.js; qjs --module t.js
! grep -rnE '\bgetUser\b' lib`,
	},
	{
		name:   "js-routes",
		prompt: "Write route.js, an ES module that exports shortest(edges, from, to). edges is a list of [a, b, cost] for one-way roads with a cost of 0 or more. It returns {cost, path} for the cheapest way, path being the list of places from start to end, or null when there is none. From a place to itself costs 0. It must be quick for 20,000 places and 100,000 roads.",
		files:  map[string]string{"README.txt": "The route finder goes here.\n"},
		hidden: map[string]string{"t.js": `import { shortest } from "./route.js";
` + assert + `const e = [["a", "b", 7], ["a", "c", 3], ["c", "b", 1], ["b", "d", 2], ["c", "d", 8], ["d", "a", 0]];
eq(shortest(e, "a", "d"), { cost: 6, path: ["a", "c", "b", "d"] }, "a to d"); eq(shortest(e, "a", "x"), null, "no way"); eq(shortest(e, "a", "a"), { cost: 0, path: ["a"] }, "itself"); eq(shortest([["a", "b", 1]], "b", "a"), null, "one way");
const n = 20000, big = []; for (let i = 0; i < n - 1; i++) { big.push([i, i + 1, 1]); for (let k = 0; k < 4; k++) big.push([i, (i * 7919 + k * 104729) % n, 1000000]); }
const t = Date.now(), r = shortest(big, 0, n - 1); eq([r.cost, r.path.length], [n - 1, n], "big"); if (Date.now() - t > 15000) throw new Error("slow: " + (Date.now() - t));
`},
		check: "timeout 60 qjs --module t.js",
	},
	{
		name:   "shell-log",
		prompt: "Write top.sh, a shell script. `sh top.sh access.log` prints the three client addresses with the most answers of status 500 or above, most first, as `count address`; equal counts are ordered by address. It must work for any file of this format, also one with fewer than three such addresses. Then run it and put its output for access.log into top.txt.",
		files: map[string]string{"access.log": `10.0.0.1 - - [24/Dec/2026:10:00:00 +0000] "GET /a HTTP/1.1" 500 12
10.0.0.2 - - [24/Dec/2026:10:00:01 +0000] "GET /500 HTTP/1.1" 200 500
10.0.0.3 - - [24/Dec/2026:10:00:02 +0000] "POST /b HTTP/1.1" 503 0
10.0.0.1 - - [24/Dec/2026:10:00:03 +0000] "GET /a b HTTP/1.1" 502 12
10.0.0.4 - - [24/Dec/2026:10:00:04 +0000] "GET /a HTTP/1.1" 404 12
10.0.0.10 - - [24/Dec/2026:10:00:05 +0000] "GET /a HTTP/1.1" 500 12
10.0.0.5 - - [24/Dec/2026:10:00:06 +0000] "GET /a HTTP/1.1" 500 12
10.0.0.3 - - [24/Dec/2026:10:00:07 +0000] "GET /a HTTP/1.1" 500 12
10.0.0.3 - - [24/Dec/2026:10:00:08 +0000] "GET /a HTTP/1.1" 599 12
`},
		hidden: map[string]string{"other.log": "9.9.9.9 - - [x y] \"GET /500 HTTP/1.1\" 200 1\n8.8.8.8 - - [x y] \"GET / HTTP/1.1\" 500 1\n"},
		check: `want="$(printf '3 10.0.0.3\n2 10.0.0.1\n1 10.0.0.10')"
norm() { sed 's/^ *//; s/  */ /g; s/ *$//'; }
test "$(norm < top.txt)" = "$want"; test "$(sh top.sh access.log | norm)" = "$want"; test "$(sh top.sh other.log | norm)" = "1 8.8.8.8"`,
	},
	{
		name:   "sql-report",
		prompt: "orders.csv and customers.csv belong together by customer_id. Write into result.csv, with the header line name,total, the customers whose paid orders of 2026 add up to more than 100, highest total first. The totals have two decimals. Amounts are in cents.",
		files: map[string]string{
			"customers.csv": "customer_id,name\n1,\"Lee, Ann\"\n2,Bo\n3,Cy\n4,Di\n",
			"orders.csv":    "order_id,customer_id,date,amount,status\n1,1,2026-01-05,9950,paid\n2,1,2026-02-01,100,paid\n3,1,2025-12-31,99999,paid\n4,2,2026-03-01,10000,paid\n5,3,2026-04-01,5000,paid\n6,3,2026-12-31,15025,paid\n7,4,2026-05-01,50000,open\n8,2,2026-06-01,500,refunded\n",
		},
		check: `test "$(sqlite3 :memory: '.import --csv result.csv r' 'select name || "|" || total from r')" = "$(printf 'Cy|200.25\nLee, Ann|100.50')" && test "$(head -1 result.csv | tr -d '\r')" = "name,total"`,
	},
	{
		name:   "json-config",
		prompt: "services.json lists services. Write deps.json: an object that has, for each service, the sorted list of all the services it needs, directly or through others. A service may appear in its own list only if it is in a circle.",
		files:  map[string]string{"services.json": `{"services":[{"name":"web","needs":["api","cdn"]},{"name":"api","needs":["db","auth"]},{"name":"auth","needs":["db","mail"]},{"name":"mail","needs":["auth"]},{"name":"db"},{"name":"cdn","needs":[]}]}`},
		check:  `test "$(jq -cS . deps.json)" = '{"api":["auth","db","mail"],"auth":["auth","db","mail"],"cdn":[],"db":[],"mail":["auth","db","mail"],"web":["api","auth","cdn","db","mail"]}'`,
	},
	{
		name:   "excel-read",
		prompt: "book.xlsx is an Excel file with one sheet: names in column A and numbers in column B, with a header. Put the name with the largest number and that number into max.txt as `name number`.",
		files: map[string]string{
			".x/ct.xml":     `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/><Override PartName="/xl/sharedStrings.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sharedStrings+xml"/></Types>`,
			".x/rels.xml":   `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`,
			".x/wb.xml":     `<?xml version="1.0" encoding="UTF-8"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="S" sheetId="1" r:id="rId1"/></sheets></workbook>`,
			".x/wbrels.xml": `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/sharedStrings" Target="sharedStrings.xml"/></Relationships>`,
			".x/ss.xml":     `<?xml version="1.0" encoding="UTF-8"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="5" uniqueCount="5"><si><t>name</t></si><si><t>n</t></si><si><t>Oslo</t></si><si><t>Rome</t></si><si><t>Bern</t></si></sst>`,
			".x/sheet.xml":  `<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c></row><row r="2"><c r="A2" t="s"><v>3</v></c><c r="B2"><v>17</v></c></row><row r="3"><c r="A3" t="s"><v>4</v></c><c r="B3"><v>120</v></c></row><row r="4"><c r="A4" t="s"><v>2</v></c><c r="B4"><v>99</v></c></row></sheetData></worksheet>`,
			".x/make.sql":   "create virtual table z using zipfile('book.xlsx');\ninsert into z(name,data) values('[Content_Types].xml',readfile('.x/ct.xml')),('_rels/.rels',readfile('.x/rels.xml')),('xl/workbook.xml',readfile('.x/wb.xml')),('xl/_rels/workbook.xml.rels',readfile('.x/wbrels.xml')),('xl/sharedStrings.xml',readfile('.x/ss.xml')),('xl/worksheets/sheet1.xml',readfile('.x/sheet.xml'));\n",
			".x/make.py":    "import zipfile\nz = zipfile.ZipFile('book.xlsx', 'w', zipfile.ZIP_DEFLATED)\nfor n, f in {'[Content_Types].xml': 'ct', '_rels/.rels': 'rels', 'xl/workbook.xml': 'wb', 'xl/_rels/workbook.xml.rels': 'wbrels', 'xl/sharedStrings.xml': 'ss', 'xl/worksheets/sheet1.xml': 'sheet'}.items():\n    z.write('.x/' + f + '.xml', n)\nz.close()\n",
		},
		setup: "if command -v sqlite3 > /dev/null; then sqlite3 :memory: < .x/make.sql; else python3 .x/make.py; fi; rm -r .x; test -s book.xlsx",
		check: `test "$(tr -s ' \n' ' ' < max.txt | sed 's/ $//')" = "Bern 120"`,
	},
	{
		name:    "go-write",
		prompt:  "Write retry.go, a Go file of package retry. It has one function: func Do(ctx context.Context, tries int, wait time.Duration, f func(context.Context) error) error. It calls f until f returns nil or has been called tries times, waits between the calls, twice as long each time, and returns nil or f's last error. It stops waiting at once when ctx ends, and then returns an error that errors.Is finds both ctx.Err() and f's last error in. With tries below 1 it calls f once. There may be no Go here to compile it: read it again with care.",
		files:   map[string]string{"go.mod": "module example.com/retry\n\ngo 1.24\n"},
		checker: "go",
		hidden: map[string]string{"retry_test.go": `package retry

import (
	"context"
	"errors"
	"testing"
	"time"
)

var boom = errors.New("boom")

func TestDo(t *testing.T) {
	n := 0
	began := time.Now()
	err := Do(context.Background(), 3, 20*time.Millisecond, func(context.Context) error { n++; if n < 3 { return boom }; return nil })
	if took := time.Since(began); err != nil || n != 3 || took < 60*time.Millisecond || took > 400*time.Millisecond {
		t.Errorf("%v after %d calls in %v", err, n, took)
	}
	n = 0
	began = time.Now()
	if err := Do(context.Background(), 2, 10*time.Millisecond, func(context.Context) error { n++; return boom }); !errors.Is(err, boom) || n != 2 || time.Since(began) > 25*time.Millisecond+200*time.Millisecond {
		t.Errorf("%v after %d calls", err, n)
	}
	n = 0
	if err := Do(context.Background(), 0, time.Hour, func(context.Context) error { n++; return boom }); !errors.Is(err, boom) || n != 1 {
		t.Errorf("%v after %d calls", err, n)
	}
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stop()
	began = time.Now()
	if err := Do(ctx, 5, time.Hour, func(context.Context) error { return boom }); !errors.Is(err, boom) || !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > time.Second {
		t.Errorf("%v after %v", err, time.Since(began))
	}
}
`},
		check: "go vet ./... && go test ./...",
	},
	{
		name:    "go-review",
		prompt:  "count.go has mistakes that show when Add is called from many goroutines, and one that shows with an empty Counter. Fix them. Keep the functions and what they return. There may be no Go here to compile it.",
		files:   map[string]string{"go.mod": "module example.com/count\n\ngo 1.24\n", "count.go": "package count\n\nimport \"sort\"\n\n// Counter counts words. Its zero value is ready to use.\ntype Counter struct {\n\tn map[string]int\n}\n\n// Add counts w once more.\nfunc (c Counter) Add(w string) {\n\tc.n[w]++\n}\n\n// Top returns the most counted words, at most k, most first, equal ones by name.\nfunc (c *Counter) Top(k int) []string {\n\tvar ws []string\n\tfor w := range c.n {\n\t\tws = append(ws, w)\n\t}\n\tsort.Slice(ws, func(i, j int) bool { return c.n[ws[i]] > c.n[ws[j]] })\n\treturn ws[:k]\n}\n"},
		checker: "go",
		hidden: map[string]string{"count_test.go": `package count

import (
	"slices"
	"sync"
	"testing"
)

func TestCounter(t *testing.T) {
	var c Counter
	if got := c.Top(3); len(got) != 0 {
		t.Errorf("empty: %v", got)
	}
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				c.Add("b")
				c.Add("a")
			}
			c.Add("c")
			c.Top(1)
		}()
	}
	wg.Wait()
	c.Add("c")
	if got := c.Top(2); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("top 2: %v", got)
	}
	if got := c.Top(9); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("top 9: %v", got)
	}
}
`},
		check: "go vet ./... && go test -race ./...",
	},
	{
		name:    "python-write",
		prompt:  "Write spans.py with a function merge(spans). spans is a list of (start, end) pairs of numbers, in any order. It returns a list of tuples, sorted, in which spans that overlap or touch are joined. It does not change its argument, and it raises ValueError for a span whose end is before its start. There may be no Python here to run it.",
		files:   map[string]string{"README.txt": "The module goes here.\n"},
		checker: "python",
		hidden: map[string]string{"t.py": `from spans import merge
a = [(5, 7), (1, 3), (3, 4), (6, 9), (20, 20)]
b = list(a)
assert merge(a) == [(1, 4), (5, 9), (20, 20)], merge(a)
assert a == b, "changed its argument"
assert merge([]) == []
assert merge([(1, 10), (2, 3)]) == [(1, 10)]
assert merge([[1.5, 2], (2, 2.5)]) == [(1.5, 2.5)]
try:
    merge([(2, 1)])
except ValueError:
    pass
else:
    raise AssertionError("no ValueError")
`},
		check: "python3 t.py",
	},
}
