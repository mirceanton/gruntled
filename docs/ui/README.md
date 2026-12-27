# UI mocks

Approved mocks for the private UI. Clone the repo and open `index.html` to see every screen, or the separate pages below.
The runs, plans and pull requests are made up, and all addresses come from documentation ranges.

| Page | Shows |
|---|---|
| `overview.html` | Units that drifted, what needs attention, open pull requests and recent runs |
| `run.html` | One run: totals, changed units and each plan, riskiest first |
| `failed.html` | A failed apply, the units it blocked and what was applied |
| `blocked.html` | Applies blocked by an unsaved state, with the recovery steps |
| `clear.html` | The overview when nothing needs attention |
| `history.html` | All runs, filtered by kind and result |

## What to carry into the app

Match the layout, wording and behaviour of these pages. Turn the repeated parts, such as status cards, rows, badges and
plans, into Go templates.

- **Values are text.** Let `html/template` escape everything. The mocks build HTML from strings only because their data is fixed.
- **Colour never stands alone.** Every status and count also has a word.
- **Works without JavaScript.** Plans open and close with `<details>`, the theme follows the system, and the run filters
  submit as an ordinary form. The mock filters need JavaScript, so the app has to add the form handling.
- **JavaScript adds** the theme switch, instant filtering, "Collapse all", the Copy buttons and highlighting in the unit list.
- **Phones** show only the units that need attention, and stack each row's badges and time under its title.
- **Placeholder links** such as "View on GitHub" and "View drift" need real targets.

## Changing the mocks

The app doesn't use these files: its templates and styles are in `internal/ui`. To change how the app looks, change those.

Edit `build.py`, `sample.py` or `app.css`. The HTML pages and `gruntled.css` are generated:

```bash
npm install --ignore-scripts && npm run build
```

`licenses/` covers what the generated files include: Basecoat, the Geist fonts and Lucide icons.
