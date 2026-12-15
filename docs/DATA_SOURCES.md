# Data sources: free public food databases (GYST-194, Issue #282)

`lifeops foods import` loads four pinned files into `nutrition_foods`, per 100 g,
with `data_provenance = database`. The code in `internal/foodimport/foodimport.go`
holds the same URLs, sizes and hashes as the tables below; a test
(`TestPinsMatchDataSourcesDoc`) fails if they differ. **No dataset file is ever
committed**: only these pins. `.gitignore` guards the downloaded file names.

Checked on 2026-11-24 from the official pages named below.

## Source: USDA FoodData Central

- Owner and source: U.S. Department of Agriculture, Agricultural Research Service,
  FoodData Central (<https://fdc.nal.usda.gov>). USDA FoodData Central is the
  source of the three `usda_fdc` datasets.
- Licence: public domain, CC0 1.0 Universal (FoodData Central API guide,
  "Licensing": <https://fdc.nal.usda.gov/api-guide/>). No permission is needed.
  USDA asks that FoodData Central be listed as the source.
- Credit line: "U.S. Department of Agriculture, Agricultural Research Service.
  FoodData Central, 2026. fdc.nal.usda.gov."
- In the app: a USDA food's search result ends with "· USDA".

| `--source` | Dataset | `dataset_version` | Foods in file | Bytes | sha256 |
|---|---|---|---|---|---|
| `usda_fdc_foundation` | Foundation Foods, 2026-10-29 (JSON) | `fdc-foundation-2026-10-29` | 424 | 696866 | `dd414cc9f1a132626bad354ef6655972c78b44aff14f16114dc899708663c579` |
| `usda_fdc_sr_legacy` | SR Legacy, 2018-04 (JSON, final release) | `fdc-sr-legacy-2018-04` | 7,793 | 13456312 | `0fe8ae486a2c8eb42cb96413f058deb51863a46c8fb8eeb4b1fb45006dd338ef` |
| `usda_fdc_fndds` | FNDDS 2021-2023, released 2024-10-31 (JSON) | `fdc-fndds-2024-10-31` | 5,432 | 3835292 | `dfb06ae7ddc397ccd570b91c14b75438ab2ba39f64f22d321f61d4a52a77f3eb` |

URLs:

- Foundation: <https://fdc.nal.usda.gov/fdc-datasets/FoodData_Central_foundation_food_json_2026-10-29.zip>
- SR Legacy: <https://fdc.nal.usda.gov/fdc-datasets/FoodData_Central_sr_legacy_food_json_2018-04.zip>
- FNDDS: <https://fdc.nal.usda.gov/fdc-datasets/FoodData_Central_survey_food_json_2024-10-31.zip>

Nutrient ids (all per 100 g): energy kcal 1008, else 2048 (Atwater specific), else
2047 (Atwater general); protein 1003; carbohydrate by difference 1005 (no
fallback: 1050 "by summation" is a different measure); fat 1004, else 1085 (NLEA
total fat); fibre 1079, else 2033 (AOAC 2011.25). `provider_id` is the `fdcId`.

SR Legacy foods in the categories "Fast Foods" and "Restaurant Foods" are old brand
data. Their stored name ends with " (older numbers)" (Jay's answer to Q2).

## Source: Canadian Nutrient File (CNF) 2026

- Owner and source: Health Canada, Canadian Nutrient File 2026
  (<https://open.canada.ca/data/dataset/1b6139bd-ed7e-4043-bc28-ff00e10f3109>).
- Licence: Open Government Licence - Canada 2.0
  (<https://open.canada.ca/en/open-government-licence-canada>). It is not public
  domain: the licence conditions below apply.
- Credit line, required by the CNF 2026 Users' Guide (Copyright Guidelines, p. 45)
  and shown wherever the data is documented:
  **(Canadian Nutrient File, Health Canada, 2026)**, under the Open Government
  Licence - Canada, <https://open.canada.ca/en/open-government-licence-canada>.
- Conditions kept by the importer and the app: nutrient values are stored exactly
  as published and never modified (names may be shortened to fit 120 characters);
  GYST does not present the data as official or endorsed by Health Canada; CNF
  rows are labelled "Canadian Nutrient File" in the app (a search result ends with
  "· Canadian Nutrient File"). The source USDA data in the file is acknowledged
  above as USDA FoodData Central.
- No CNF row or value is copied into this repository: the test fixture is made up.

| `--source` | Dataset | `dataset_version` | Foods in file | Bytes | sha256 |
|---|---|---|---|---|---|
| `cnf` | CNF 2026, all-files ZIP | `cnf-2026` | 5,993 (2,464 imported) | 26656195 | `f5faad8977ee6bbdd9d69c8649077cacd87d8658ad200509a4047db1e29edcdd` |

URL: <https://open.canada.ca/data/dataset/1b6139bd-ed7e-4043-bc28-ff00e10f3109/resource/019f2a90-e3a9-489d-b6e1-f74f4ba1d006/download/cnf_fcen_all-files-data_2026.zip>

Files read: `Food_Name.csv` and `Nutrient_Amount.csv` (UTF-8 with a BOM). Nutrient
codes (per 100 g): 208 kcal, 203 protein, 205 carbohydrate by difference, 204 fat
(total lipids), 291 fibre (total dietary). `provider_id` is `Food_Code`.

Jay's answer to Q1: the 3,529 CNF foods with `Food_Source_Code` 0 ("based on data
from USDA: no changes") are skipped, counted as `cnf_usda_copy`, because the USDA
import already holds them. Search also shows one row per identical food name.
CNF foods in food group 21 "Fast Foods" get the " (older numbers)" suffix.

## What the importer stores and skips

A missing nutrient is stored as NULL, never 0 (`docs/RULES.md` 3.2). A food is
skipped, and counted by reason, when it is malformed or has no id (`malformed`),
has no name (`no_name`), has none of the five nutrients (`no_nutrients`), repeats an
id already imported (`duplicate_id`), publishes the same nutrient twice with
different amounts (`ambiguous_nutrient`), or would break a table limit
(`out_of_range_kcal`, `out_of_range_protein_g`, `out_of_range_carbs_g`,
`out_of_range_fat_g`, `out_of_range_fiber_g`; 10 Foundation foods have a small
negative carbohydrate value). Names over 120 characters are cut at the last ", " or
"; " and end with an ellipsis (`name_shortened`).

A re-run of the same file changes nothing. A new release adds a version and sets
`superseded_at` on the old one; foods missing from the file are archived (only
`archived_at` is set). Rows are never deleted or edited, so a diary item keeps the
exact name and numbers it was logged with. The importer refuses the whole run,
dry run or apply, if the file holds no foods or fewer than half of the family's
current foods.

### Food groups (GYST-243)

Each food's group, as the dataset publishes it, is stored beside the food in
`nutrition_food_groups` (key: provider and provider id, not version), not in
`nutrition_foods`: the catalogue rows stay immutable. The text keeps its source
prefix: `fdc:Sweets` (Foundation and SR Legacy `foodCategory`), `fndds:Yogurt, Greek`
(FNDDS `wweiaFoodCategoryDescription`; its numeric code is a different number for
every food, so the description is the key) and `cnf:19` (`CNF_Food_Group_Code`).
`internal/services/food_category.go` turns a group into one of nine icon
categories when a row is drawn, so a change of that table needs no re-import. A
group no table knows, or none, draws the "other" icon.

An import writes the group of every food it reads, unchanged foods included (a
re-run adds no version, only the group row). A dry run writes nothing. Foods
imported before GYST-243 therefore show the "other" icon until the four imports
are run again after deploy (safe to repeat). The importer also refuses to run
until `20261212100000_nutrition_food_groups.sql` is applied.

## Saved photo foods are not a data source

The owner's saved photo foods (provider `user`, id `photo:...`, GYST-241) live in
the same table but belong to no database family. The importer and the archive SQL
below select by their own provider or by the `fdc-`/`cnf-` prefixes, and a saved
food's `dataset_version` holds an `ai:` mask (for example
`ai:kcal,protein_g,carbs_g,fat_g`), so neither ever matches it. In search and the
photo match an AI-saved food ranks last in its match group and a food whose
numbers the owner typed ranks like My foods (`docs/HEALTH_CORE.md`).

## Jay: production import

Only Jay runs `--apply`, after a verified backup. Agents never run it against
`data/` or production. Run it on the host. Run every `docker compose` command
from the deploy directory, `cd /srv/server/repos/gyst-lifeops` (or pass `-f
/srv/server/repos/gyst-lifeops/docker-compose.yml`). Keep the downloads in a
scratch folder outside that checkout, for example `~/foods-import`.

1. Download the four files from the URLs above into a scratch folder and check
   each with `sha256sum` against the table. (`lifeops` checks again and refuses a
   file that does not match.)
2. `docker compose exec -T gyst-lifeops /app/lifeops backup`: it must print
   `verified:    integrity_check ok`. Note the file name it printed.
3. `docker cp <file> gyst-lifeops:/tmp/` for each of the four files.
4. Dry run each source and read the counts; nothing is written:
   `docker compose exec -T gyst-lifeops /app/lifeops foods import -source usda_fdc_foundation -file /tmp/FoodData_Central_foundation_food_json_2026-10-29.zip`
5. Apply in this order: `usda_fdc_foundation`, `usda_fdc_fndds`, `usda_fdc_sr_legacy`,
   `cnf` (add `-apply`). Each is safe to repeat.
6. Search "apple" and "kitkat" in the app.
7. `docker compose exec -T gyst-lifeops rm /tmp/<each file>`; delete the scratch downloads.

Expected counts on the pinned files (an apply on an empty catalogue): Foundation
inserted 413, skipped 11; FNDDS inserted 5,431, skipped 1; SR Legacy inserted 7,793,
skipped 0; CNF inserted 2,464, skipped 3,529 (`cnf_usda_copy`). Total 16,101 rows,
about 5 MB.

## Rollback

Preferred: restore the verified backup from step 2 (`docs/runbooks/restore.md`,
Part B). Foods logged in the diary after the import would be lost with it.

Without a restore, a bad import is hidden by archiving its dataset family. Rows
cannot be deleted, and archiving changes nothing a diary item shows. Replace the
instant with the current UTC time in the same 30-character format
(`YYYY-MM-DDTHH:MM:SS.000000000Z`) and the `dataset_version` prefix with the
family to hide (`fdc-foundation-`, `fdc-fndds-`, `fdc-sr-legacy-` or `cnf-`):

```sql
UPDATE nutrition_foods SET archived_at = '2026-01-01T00:00:00.000000000Z'
 WHERE dataset_version LIKE 'cnf-%' AND superseded_at IS NULL AND archived_at IS NULL;
```
