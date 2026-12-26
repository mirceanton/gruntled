"""Builds the mock pages. Usage: python3 build.py <folder with node_modules>. See README.md."""
import html, pathlib, re, shutil, subprocess, sys
from sample import CHANGED, GROUPS, KINDS, R, RUNS, S, UNITS

OUT, TOOLS = pathlib.Path(__file__).parent, pathlib.Path(sys.argv[1]).resolve()
e = html.escape


def icon(name, cls="size-4"):
    svg = (TOOLS / f"node_modules/lucide-static/icons/{name}.svg").read_text()
    svg = re.sub(r"<!--.*?-->|\s*class=\"[^\"]*\"", "", svg, flags=re.S)
    return re.sub(r"\s+", " ", svg.replace("<svg", f'<svg aria-hidden="true" class="{cls} shrink-0"', 1)).strip()


def badge(text, tone="quiet", ic=""):
    return f'<span class="badge tint {tone}" data-variant="outline">{icon(ic, "size-3.5") if ic else ""}{text}</span>'


def btn(text, href="#", variant="outline", ic=""):
    return f'<a class="btn" data-variant="{variant}" data-size="sm" href="{href}">{text}{icon(ic) if ic else ""}</a>'


def counts(c, empty="No changes"):
    if not c:
        return f'<span class="text-sm text-muted-foreground">{empty}</span>'
    return '<span class="flex flex-wrap gap-1.5">' + "".join(badge(f"{c[k]} {k}", k) for k in KINDS if c.get(k)) + "</span>"


def plan(text):
    def line(l):
        m = re.match(r"\s*(-/\+|\+|-|~)\s", l)
        k = {"+": "create", "-": "destroy", "~": "update", "-/+": "replace"}[m[1]] if m else ("about" if l.lstrip().startswith("#") else "")
        return f'<span{f" class={k}" if k else ""}>{e(l) or " "}</span>'
    return '<pre class="code" tabindex="0">' + "".join(line(l) for l in text.strip("\n").split("\n")) + "</pre>"


def leaf(u):
    """Short name: the last part of the path, plus its parent where that is needed to tell units apart."""
    head, _, tail = u.rpartition("/")
    parent = head.rpartition("/")[2]
    return f"{parent}/{tail}" if parent in ("dhcp", "wireguard") else tail


def unit_map(marked, tone, word, ic):
    """Every unit by name on wide screens. Phones show only the units that need attention, plus a count."""
    def chip(u):
        on = u in marked
        cls = f"tint {tone} font-medium" if on else "text-muted-foreground border border-border max-sm:hidden"
        return (f'<li class="inline-flex items-center gap-1.5 rounded-md px-2 py-1 text-[13px] {cls}" title="{e(u)}">'
                f'{icon(ic if on else "check", "size-3.5")}{e(leaf(u))}<span class="sr-only">: {word if on else "in sync"}</span></li>')
    groups = "".join(
        f'<div class="{"" if any(u in marked for u in us) else "max-sm:hidden"} grid gap-2 sm:grid-cols-[8.5rem_minmax(0,1fr)]">'
        f'<h3 class="text-sm font-medium sm:pt-1">{g}</h3><ul class="flex flex-wrap gap-1.5">{"".join(chip(u) for u in us)}</ul></div>'
        for g, us in GROUPS.items())
    rest = len(UNITS) - len(marked)
    return f'<section class="grid gap-4">{groups}<p class="text-sm text-muted-foreground sm:hidden">{rest} units in sync</p></section>'


def status(tone, ic, title, text, extra="", actions=""):
    return (f'<div class="card status {tone} overflow-hidden pt-0!"><header class="flex! flex-wrap items-start gap-4 py-6">'
            f'<span class="tint grid size-11 shrink-0 place-items-center rounded-full">{icon(ic, "size-5")}</span>'
            f'<div class="min-w-0 flex-1 basis-64"><h1 class="text-2xl font-semibold tracking-tight text-balance sm:text-[28px] sm:leading-9">{title}</h1>'
            f'<p class="mt-1.5 max-w-[68ch] text-[15px] leading-6 text-muted-foreground">{text}</p></div>{actions}</header>{extra}</div>')


def heading(title, right=""):
    return f'<div class="mb-3 flex flex-wrap items-center justify-between gap-3"><h2 class="text-lg font-semibold tracking-tight">{title}</h2>{right}</div>'


def rows(items):
    return f'<ul class="card gap-0! divide-y divide-border overflow-hidden py-0!">{"".join(items)}</ul>'


def row(ic, title, sub, result, changes, right, href="#", attrs="", spin=False):
    return (f'<li {attrs}><a href="{href}" class="grid grid-cols-[auto_minmax(0,1fr)] items-center gap-x-4 gap-y-2.5 px-5 py-4 hover:bg-muted/60 '
            f'md:grid-cols-[auto_minmax(0,1fr)_7rem_20.5rem_8rem]">'
            f'<span class="text-muted-foreground">{icon(ic, "size-[18px]" + (" animate-spin" if spin else ""))}</span>'
            f'<span class="min-w-0"><b class="block text-[15px] font-medium">{title}</b><small class="block text-sm text-muted-foreground">{sub}</small></span>'
            f'<span class="col-start-2 flex flex-wrap items-center gap-1.5 md:contents"><span>{result}</span><span>{changes}</span>'
            f'<span class="text-sm text-muted-foreground whitespace-nowrap max-md:basis-full md:text-right">{right}</span></span></a></li>')


KIND_ICON = {"PR plan": "git-pull-request", "Apply": "rocket", "Drift check": "radar"}
RESULT = {"Planned": ("quiet", ""), "Applied": ("ok", "check"), "Clean": ("ok", "check"), "Drifted": ("warn", "triangle-alert"), "Failed": ("bad", "x")}


def run_rows(rs):
    return rows(row(KIND_ICON[k], e(what), f"{k}, took {took}", badge(r, *RESULT[r]), counts(c), when, PAGE.get(link, "#"),
                    f'data-kind="{k}" data-result="{r}"') for when, k, what, r, c, took, link in rs)


def prs():
    return "<section>" + heading("Open pull requests") + rows([
        row("loader-circle", "#193 Update the routeros provider", "Started 14:06", badge("Planning", "info"),
            '<span class="text-sm text-muted-foreground">Changes not known yet</span>', "", spin=True),
        row("git-pull-request", "#192 Move guest Wi-Fi to its own VLAN", "Planned 14:03", badge("High risk", "bad"), counts(RUNS[0][4]), "", PAGE["run"]),
        row("git-pull-request", "#190 Allow the media player to reach the NAS", "Planned 13:41", badge("Low risk", "ok"), counts({"create": 1}), ""),
    ]) + "</section>"


def recent(rs):
    return "<section>" + heading("Recent runs", btn("All runs", PAGE["history"], "ghost", "chevron-right")) + run_rows(rs) + "</section>"


def todo(items):
    return ('<section>' + heading("Needs attention") + '<div class="grid gap-4 lg:grid-cols-2">' + "".join(
        f'<article class="card gap-0! overflow-hidden py-0!"><header class="flex! items-start gap-3 px-5! py-4"><span class="tint {tone} grid size-8 shrink-0 place-items-center rounded-full">{icon(ic)}</span>'
        f'<div class="min-w-0"><h3 class="text-base leading-6! font-medium">{t}</h3><p class="mt-0.5 text-sm text-muted-foreground">{p}</p></div></header>'
        f'<div class="flex-1 border-y border-border bg-muted/50 px-0!">{x}</div><footer class="border-0! bg-transparent! px-5! py-3!">{btn(b, h, "outline", "chevron-right")}</footer></article>'
        for tone, ic, t, p, b, h, x in items) + "</div></section>")


def shell(nav, now, body, busy=False):
    link = lambda k, t, ic: (f'<a href="{PAGE[k]}"{" aria-current=page" if k == nav else ""} class="inline-flex min-h-11 items-center gap-2 rounded-md px-3 text-sm font-medium '
                             f'text-muted-foreground hover:text-foreground aria-[current=page]:bg-muted aria-[current=page]:text-foreground sm:min-h-9">{icon(ic)}{t}</a>')
    logo = ('<svg aria-hidden="true" viewBox="0 0 28 28" class="size-7 shrink-0"><rect width="28" height="28" rx="8" fill="var(--primary)"/>'
            '<path d="M8 14.5c1.2 4 10.800 4 12 0M10 9.500v1M18 9.500v1" fill="none" stroke="var(--primary-foreground)" stroke-width="2.400" stroke-linecap="round"/></svg>')
    dot = f'<span class="{"info" if busy else "quiet"} size-2 rounded-full bg-(--tone)"></span>'
    return (f'<header class="border-b border-border bg-card"><div class="mx-auto flex max-w-[1200px] flex-wrap items-center gap-x-4 gap-y-1 px-4 py-2.5 sm:px-6 lg:gap-x-6">'
            f'<div class="flex min-w-0 items-center gap-2.5 max-md:max-w-[calc(100%-4rem)]">{logo}<b class="font-semibold tracking-tight">gruntled</b><span class="truncate text-sm text-muted-foreground"><span class="max-sm:hidden">mirceanton/</span>mikrotik-terraform</span></div>'
            f'<button type="button" hidden data-theme-switch class="btn ml-auto md:order-last md:ml-0" data-variant="ghost" data-size="icon">{icon("sun", "size-[18px] sun")}{icon("moon", "size-[18px] moon")}</button>'
            f'<nav aria-label="Main" class="flex gap-1 max-md:order-1 max-md:basis-full">{link("overview", "Overview", "layout-dashboard")}{link("history", "Runs", "history")}</nav>'
            f'<span class="flex items-center gap-2 text-sm text-muted-foreground max-md:order-2 md:ml-auto">{dot}{now}</span></div></header>'
            f'<main class="mx-auto grid max-w-[1200px] gap-8 px-4 py-6 sm:px-6 sm:py-8 [&>*]:min-w-0">{body}</main>')


DRIFT = plan("""
# dns-server
  ~ routeros_ip_dns_record.this["printer"]
      ~ address = "192.0.2.30" -> "192.0.2.31"
# dhcp/trusted
  + routeros_ip_dhcp_server_lease.this["laptop"]
""")
RISKY = plan("""
# firewall
  - routeros_ip_firewall_filter.rules["guest-to-lan"]
# dhcp/guest
-/+ routeros_ip_dhcp_server.this
      ~ interface = "bridge" -> "vlan-guest" # forces replacement
""")


def overview():
    return shell("overview", "Planning #193. Checked GitHub 20 seconds ago",
        status("warn", "triangle-alert", "2 units have drifted",
               "The other 25 match the code, as of the check at 06:24. The next apply will undo the drift.",
               unit_map({f"{S}/dns-server", f"{S}/dhcp/trusted"}, "warn", "drifted", "triangle-alert"))
        + todo([("warn", "radar", "Drift in dns-server and dhcp/trusted", "1 to create and 1 to update. First seen today at 06:24.", "View drift", "#", DRIFT),
                ("bad", "git-pull-request", "#192 destroys and replaces resources", "1 to destroy and 1 to replace, in firewall and dhcp/guest.", "Review plan", PAGE["run"], RISKY)])
        + prs() + recent(RUNS[:5]), busy=True)


def blocked():
    u = "mikrotik/switch-crs310"
    steps = [("Open a shell in the runner container, then go to the unit’s directory in the apply checkout.", "find /data/work/apply -name errored.tfstate"),
             ("Compare the serial number of the saved file with the stored state. Continue only if the saved file’s is higher.", "tofu state pull | jq .serial\njq .serial errored.tfstate"),
             ("Push the saved state, then move the file out of the checkout.", "tofu state push errored.tfstate"),
             ("Allow applies again. This refuses if a recovery file is still there.", "gruntled unblock")]
    li = "".join(f'<li class="grid grid-cols-[auto_minmax(0,1fr)] gap-4"><span class="grid size-7 place-items-center rounded-full bg-muted text-sm font-semibold">{i}</span>'
                 f'<div class="grid grid-cols-[minmax(0,1fr)] gap-3 pt-0.5"><p class="max-w-[70ch] text-[15px]">{t}</p><div class="flex items-center gap-2 rounded-lg border border-border bg-muted/50 pr-2 max-sm:-ml-11 max-sm:flex-col max-sm:items-stretch max-sm:gap-0 max-sm:pr-0" data-copy>'
                 f'<pre class="code min-w-0 flex-1" tabindex="0">{"".join("<span>" + " ".join(f"<i>{e(w)}</i>" for w in l.split(" ")) + "</span>" for l in c.split(chr(10)))}</pre></div></div></li>'
                 for i, (t, c) in enumerate(steps, 1))
    return shell("overview", "Applies blocked. Checked GitHub 35 seconds ago",
        status("bad", "octagon-x", "Applies are blocked: state wasn’t saved",
               f'The apply yesterday at 20:52 changed <code class="font-mono text-sm text-foreground">{u}</code>, but its state couldn’t be written to storage. '
               "Pull requests are still planned. Nothing will be applied until the state is recovered.",
               unit_map({u}, "bad", "state not saved", "octagon-x"))
        + f'<section>{heading("How to recover")}<div class="card"><section><ol class="grid grid-cols-[minmax(0,1fr)] gap-6">{li}</ol></section></div></section>' + prs())


def clear():
    ok = [("Today 14:24", "Drift check", "main at e02b7aa", "Clean", {}, "1m 27s", ""), ("Today 14:03", "Apply", "main at e02b7aa", "Applied", {"update": 1}, "3m 02s", "")]
    return shell("overview", "Idle. Checked GitHub 12 seconds ago",
        status("ok", "circle-check", "All 27 units match the code", "Last checked today at 14:24. The next drift check is at 22:24.", unit_map(set(), "ok", "", "check"))
        + f'<section>{heading("Open pull requests")}<div class="card items-center py-10! text-center"><span class="text-muted-foreground">{icon("git-pull-request", "size-6")}</span>'
          '<div><p class="font-medium">No open pull requests</p><p class="mt-1 text-sm text-muted-foreground">New ones are usually picked up within a minute.</p></div></div></section>'
        + recent(ok))


def slug(u):
    return "unit-" + re.sub(r"[^a-z0-9]+", "-", u.lower())


def unit(name, right, body, note="", open_=True, id_="", mono=True):
    n = f'<p class="border-b border-border px-4 py-3 text-sm text-muted-foreground">{note}</p>' if note else ""
    return (f'<details class="plan scroll-mt-4 overflow-hidden rounded-xl border border-border bg-card"{f" id={id_}" if id_ else ""}{" open" if open_ else ""}>'
            f'<summary class="flex flex-wrap items-center gap-x-3 gap-y-2 px-4 py-3 hover:bg-muted/50">{icon("chevron-right", "size-4 chev text-muted-foreground")}'
            f'<b class="min-w-0 flex-1 basis-48 max-sm:basis-[calc(100%-2rem)] font-medium wrap-anywhere {"font-mono text-sm" if mono else "text-[15px]"}">{e(name)}</b>{right}</summary>{n}{body}</details>')


def names(us):
    return '<ul class="grid gap-x-6 gap-y-1.5 px-4 py-4 font-mono text-[13px] text-muted-foreground lg:grid-cols-2">' + "".join(f'<li class="wrap-anywhere">{e(u)}</li>' for u in us) + "</ul>"


def meta(*items):
    return ('<section class="flex flex-wrap items-center gap-x-6 gap-y-2 text-sm text-muted-foreground">'
            + "".join(f'<span class="inline-flex items-center gap-2">{icon(i)}<span>{t}</span></span>' for i, t in items) + "</section>")


def run():
    same = [u for u in UNITS if u not in {c[0] for c in CHANGED}]
    assert len(same) == 22
    total = RUNS[0][4]
    note = lambda d: f'Provisional: <code class="font-mono text-foreground">{d}</code> also changes in this run, so this plan may differ once that is applied.' if d else ""
    mono = lambda t: f'<code class="font-mono text-[13px] text-foreground">{t}</code>'
    tiles = '<dl class="grid grid-cols-2 gap-3 sm:grid-cols-4">' + "".join(
        f'<div class="card {k} gap-0! px-5 py-4!"><dt class="text-sm text-muted-foreground">To {k}</dt><dd class="mt-1 text-3xl font-semibold tracking-tight text-(--tone) tabular-nums">{total[k]}</dd></div>' for k in KINDS) + "</dl>"
    index = "".join(f'<li><a href="#{slug(u)}" class="grid gap-1.5 rounded-lg px-3 py-2.5 hover:bg-muted aria-[current]:bg-muted"><b class="font-mono text-sm font-medium wrap-anywhere">{e(leaf(u))}</b>'
                    f'{counts(c)}</a></li>' for u, c, *_ in CHANGED)
    return shell("history", "Planning #193. Checked GitHub 20 seconds ago",
        status("bad", "git-pull-request", "#192 Move guest <span class=whitespace-nowrap>Wi-Fi</span> to its own VLAN",
               '<b class="font-medium text-(--tone)">High risk:</b> 1 resource will be destroyed and 1 replaced. In all, 5 of 27 units change.',
               meta(("git-merge", f'{mono("9d41c7e")} merged into main at {mono("c15c54e")}'), ("clock", "Planned today at 14:03, took 1m 48s"), ("wrench", "Terragrunt 1.2.0, OpenTofu 1.13.2")),
               btn("View on GitHub", "#", "outline", "external-link"))
        + tiles
        + f'<section class="grid items-start gap-6 lg:grid-cols-[17rem_minmax(0,1fr)]"><nav aria-label="Units that change" class="index lg:sticky lg:top-4">{heading("Units that change")}'
          f'<ol class="card gap-0.5! p-2!">{index}</ol></nav>'
          f'<div class="min-w-0">{heading("Plans, riskiest first", "<button class=btn data-variant=ghost data-size=sm type=button data-toggle>Collapse all</button>")}<div class="grid gap-3">'
        + "".join(unit(u, counts(c), plan(t), note(d), id_=slug(u)) for u, c, d, t in CHANGED)
        + unit("22 units with no changes", "", names(same), open_=False, mono=False) + "</div></div></section>", busy=True)


def failed():
    f, b, done = f"{S}/wireguard/server", [f"{S}/wireguard/peers", "1password/mikrotik-wireguard-keys"], f"{S}/dns-server"
    same = [u for u in UNITS if u not in {f, done, *b}]
    assert len(same) == 23
    err = """Error: failed to update routeros_interface_wireguard.this

  with routeros_interface_wireguard.this,
  on main.tf line 1, in resource "routeros_interface_wireguard" "this":
   1: resource "routeros_interface_wireguard" "this" {

dial tcp 192.0.2.1:8729: i/o timeout"""
    lines = "".join(f'<span{" class=destroy" if i in (0, 6) else ""}>{e(l) or " "}</span>' for i, l in enumerate(err.split("\n")))
    return shell("history", "Idle. Checked GitHub 20 seconds ago",
        status("bad", "circle-x", "Apply failed in wireguard/server",
               "It failed 3 times, so no more retries are planned. 2 units that depend on it didn’t run. The next push to main tries again.",
               meta(("git-commit-horizontal", 'main at <code class="font-mono text-[13px] text-foreground">7be10d2</code>'), ("clock", "Yesterday at 20:52, took 6m 40s"), ("rotate-ccw", "Attempt 3 of 3")),
               btn("View on GitHub", "#", "outline", "external-link"))
        + f'<section>{heading("What happened")}<div class="grid gap-3">'
        + unit(f, badge("Failed", "bad", "x"), f'<pre class="code" tabindex="0">{lines}</pre>')
        + unit("2 units didn’t run", badge("Blocked by wireguard/server", "warn", "ban"), names(b), mono=False)
        + unit(done, badge("Applied", "ok", "check") + counts({"update": 1}), plan("""
  # routeros_ip_dns_record.this["nas"] will be updated in-place
  ~ resource "routeros_ip_dns_record" "this" {
        id            = "*A"
      ~ address       = "192.0.2.20" -> "192.0.2.21"
    }
"""), "Shown as planned just before the apply.", open_=False)
        + unit("23 units with no changes", "", names(same), open_=False, mono=False) + "</div></section>")


def history():
    sel = lambda l, i, o: (f'<label for="{i}" class="grid gap-1.5 text-sm font-medium">{l}<select id="{i}" name="{i}" class="select min-h-11 w-40 text-base! sm:min-h-9 sm:text-sm!">'
                           + "".join(f"<option>{x}</option>" for x in o) + "</select></label>")
    return shell("history", "Planning #193. Checked GitHub 20 seconds ago",
        '<div><h1 class="text-2xl font-semibold tracking-tight sm:text-[28px]">Runs</h1><p class="mt-1.5 text-[15px] text-muted-foreground">Applies are kept for 90 days, and other runs for 30.</p></div>'
        '<section><form class="mb-4 flex flex-wrap items-end gap-3">' + sel("Kind", "kind", ["All kinds", "PR plan", "Apply", "Drift check"])
        + sel("Result", "result", ["All results", "Planned", "Applied", "Clean", "Drifted", "Failed"])
        + '<noscript><button class="btn" data-variant="outline">Filter</button></noscript><p id="shown" role="status" class="text-sm text-muted-foreground sm:mb-2 sm:ml-auto">Showing 6 of 6 runs</p></form>'
        + run_rows(RUNS) + "</section>", busy=True)


VIEWS = [("overview", "Overview", overview), ("run", "Run", run), ("failed", "Failed apply", failed),
         ("blocked", "Applies blocked", blocked), ("clear", "All clear", clear), ("history", "Runs", history)]

JS = """
{
  // Follows the system until someone picks a theme. The choice is remembered in this browser.
  const root = document.documentElement, system = matchMedia('(prefers-color-scheme: dark)');
  const isDark = () => root.dataset.theme ? root.dataset.theme === 'dark' : system.matches;
  const switches = document.querySelectorAll('[data-theme-switch]');
  const label = () => switches.forEach(b => { b.hidden = false; b.ariaLabel = b.title = isDark() ? 'Use light theme' : 'Use dark theme'; });
  switches.forEach(b => b.onclick = () => {
    root.dataset.theme = isDark() ? 'light' : 'dark'; label();
    try { localStorage.setItem('theme', root.dataset.theme); } catch {}
  });
  system.addEventListener('change', label);
  new MutationObserver(label).observe(root, { attributeFilter: ['data-theme'] });
  label();
  document.addEventListener('click', ev => {
    const b = ev.target.closest('[data-toggle]'); if (!b) return;
    const all = [...b.closest('section').querySelectorAll('details')], open = !all.some(d => d.open);
    all.forEach(d => d.open = open); b.textContent = open ? 'Collapse all' : 'Expand all';
  });
  document.querySelectorAll('.index a').forEach(a => a.addEventListener('click', ev => {
    ev.preventDefault();
    const d = document.getElementById(a.hash.slice(1)); d.open = true; d.scrollIntoView();
    d.querySelector('summary').focus({ preventScroll: true });
    document.querySelectorAll('.index a').forEach(x => x.toggleAttribute('aria-current', x === a));
  }));
  document.querySelectorAll('[data-copy]').forEach(box => {
    const b = document.createElement('button');
    b.type = 'button'; b.className = 'btn max-sm:self-end'; b.dataset.variant = 'ghost'; b.dataset.size = 'sm'; b.textContent = 'Copy';
    b.onclick = () => navigator.clipboard.writeText([...box.querySelectorAll('pre span')].map(s => s.textContent).join('\\n'))
      .then(() => b.textContent = 'Copied', () => b.textContent = 'Copy failed');
    box.append(b);
  });
  const k = document.getElementById('kind'), r = document.getElementById('result');
  if (k) k.onchange = r.onchange = () => {
    let shown = 0;
    k.closest('section').querySelectorAll('li').forEach(t => {
      const ok = (!k.selectedIndex || t.dataset.kind === k.value) && (!r.selectedIndex || t.dataset.result === r.value);
      t.hidden = !ok; shown += ok;
    });
    document.getElementById('shown').textContent = shown ? `Showing ${shown} of 6 runs` : 'No runs match these filters. Choose “All” to see every run.';
  };
"""
HEAD = '<!DOCTYPE html>\n<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{t}</title>'
# Runs before the first paint, so a remembered theme doesn't flash
THEME = "<script>try { const t = localStorage.getItem('theme'); if (t) document.documentElement.dataset.theme = t } catch {}</script>"

# Separate pages, for whoever implements the UI
PAGE = {k: f"{k}.html" for k, *_ in VIEWS}
(OUT / "index.html").unlink(missing_ok=True)
for k, t, fn in VIEWS:
    (OUT / f"{k}.html").write_text(HEAD.format(t=f"{t} · gruntled") + THEME + '<link rel="stylesheet" href="gruntled.css"></head><body>\n' + fn() + f"\n<script>{JS}}}\n</script></body></html>\n")

# Tailwind reads the pages above and writes only the classes they use
work = TOOLS / "build"
shutil.rmtree(work, ignore_errors=True)
work.mkdir()
for f in [OUT / "app.css", *OUT.glob("*.html")]:
    shutil.copy(f, work)
subprocess.run([str(TOOLS / "node_modules/.bin/tailwindcss"), "-i", "app.css", "-o", "gruntled.css", "--minify"], cwd=work, check=True)
css = (work / "gruntled.css").read_text()
(OUT / "gruntled.css").write_text(css)

# One combined page, for reviewing
PAGE = {k: f"#{k}" for k, *_ in VIEWS}
pick = "".join(f'<a href="#{k}">{t}</a>' for k, t, _ in VIEWS)
(OUT / "index.html").write_text(HEAD.format(t="gruntled UI mocks")
    + '<meta name="claude:search" content="Interactive mock-ups of the gruntled web UI, a read-only viewer for Terragrunt plans, applies and drift. '
      'Switch between an overview, a pull request plan, a failed apply, a blocked state, an all-clear state and run history. Clean dashboard with cards, status badges and coloured plan diffs.">'
      + THEME + '<link rel="stylesheet" href="gruntled.css">'
    + """<style>
.pick { background: #171717; color: #fff; font-size: 14px }
.pick div { display: flex; align-items: center; gap: 4px; overflow-x: auto; max-width: 1200px; margin: auto; padding-inline: 16px }
.pick span { flex: none; margin-right: 12px; color: #bdbdbd }
.pick a { flex: none; padding: 11px 12px; text-decoration: none }
.pick a[aria-current] { background: #fff; color: #171717; font-weight: 600 }
</style></head><body>
"""
    + f'<nav class="pick" aria-label="Mock screens"><div><span>Mock screens, sample data</span>{pick}</div></nav>\n'
    + "\n".join(f'<div data-view="{k}"{"" if k == "overview" else " hidden"}>{fn()}</div>' for k, _, fn in VIEWS)
    + f"""
<script>{JS}
  const show = () => {{
    const v = document.querySelector('[data-view="' + CSS.escape(location.hash.slice(1)) + '"]') || document.querySelector('[data-view]');
    document.querySelectorAll('[data-view]').forEach(x => x.hidden = x !== v);
    document.querySelectorAll('.pick a').forEach(a => a.toggleAttribute('aria-current', a.hash === '#' + v.dataset.view));
  }};
  addEventListener('hashchange', () => {{ if (location.hash.length > 1) {{ show(); scrollTo(0, 0); }} }}); show();
}}
</script></body></html>
""")
print("built", len(VIEWS), "pages,", len(css) // 1024, "KB of CSS")
