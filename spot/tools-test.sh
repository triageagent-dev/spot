# Run inside the image: the tools do what the engine is told they do.
set -euo pipefail
cd "$(mktemp -d)"
for t in qjs jq sqlite3 curl awk sed grep; do command -v "$t"; done
printf 'name,n\na,2\nb,40\n' > t.csv
test "$(sqlite3 :memory: '.import --csv t.csv t' 'select sum(n) from t')" = 42
cat > s.js <<'J'
const rows = std.loadFile(scriptArgs[1]).trim().split("\n").slice(1).map(l => l.split(","));
const f = std.open("out.json", "w"); f.puts(JSON.stringify({ sum: rows.reduce((a, r) => a + Number(r[1]), 0) })); f.close();
print("done");
J
test "$(qjs --std s.js t.csv)" = done
test "$(jq .sum out.json)" = 42
# An Excel file is a ZIP archive of XML.
sqlite3 :memory: "create virtual table z using zipfile('b.xlsx'); insert into z(name, data) values('xl/worksheets/sheet1.xml', '<v>42</v>');"
test "$(sqlite3 :memory: "select cast(data as text) from zipfile('b.xlsx')")" = '<v>42</v>'
curl -fsS -o /dev/null https://github.com
echo "tools ok"
