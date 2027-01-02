// Extras only. Without this file every page can still be read, and runs can be filtered.

// Follows the system until someone picks a theme. The choice is remembered in this browser.
const root = document.documentElement, system = matchMedia('(prefers-color-scheme: dark)');
const isDark = () => root.dataset.theme ? root.dataset.theme === 'dark' : system.matches;
const themeSwitch = document.querySelector('[data-theme-switch]');
const label = () => { themeSwitch.hidden = false; themeSwitch.ariaLabel = themeSwitch.title = isDark() ? 'Use light theme' : 'Use dark theme'; };
themeSwitch.onclick = () => {
  root.dataset.theme = isDark() ? 'light' : 'dark';
  label();
  try { localStorage.setItem('theme', root.dataset.theme); } catch {}
};
system.addEventListener('change', label);
label();

document.querySelectorAll('[data-toggle]').forEach(b => {
  const all = [...b.closest('section').querySelectorAll('details')];
  const name = () => { b.textContent = all.some(d => d.open) ? 'Collapse all' : 'Expand all'; };
  b.hidden = false;
  b.onclick = () => { const open = !all.some(d => d.open); all.forEach(d => { d.open = open; }); name(); };
  all.forEach(d => d.addEventListener('toggle', name));
});

const index = document.querySelectorAll('.index a');
index.forEach(a => a.addEventListener('click', event => {
  event.preventDefault();
  const plan = document.getElementById(a.hash.slice(1));
  plan.open = true;
  plan.scrollIntoView();
  plan.querySelector('summary').focus({ preventScroll: true });
  history.replaceState(null, '', a.hash);
  index.forEach(x => x === a ? x.setAttribute('aria-current', 'true') : x.removeAttribute('aria-current'));
}));

document.querySelectorAll('[data-copy], [data-copy-text]').forEach(box => {
  // Browsers offer the clipboard only over HTTPS and on localhost.
  if (!navigator.clipboard) return;
  const b = document.createElement('button'), floats = 'copyText' in box.dataset;
  b.type = 'button'; b.className = floats ? 'btn absolute top-2 right-2' : 'btn max-sm:self-end';
  b.dataset.variant = floats ? 'outline' : 'ghost'; b.dataset.size = 'sm'; b.textContent = 'Copy';
  b.title = box.querySelector('pre').ariaLabel;
  b.onclick = () => navigator.clipboard.writeText([...box.querySelectorAll('pre span')].map(s => s.textContent).join('\n'))
    .then(() => { b.textContent = 'Copied'; }, () => { b.textContent = 'Copy failed'; });
  box.append(b);
});

const kind = document.getElementById('kind'), result = document.getElementById('result');
if (kind) {
  const shown = document.getElementById('shown');
  const filter = () => {
    let count = 0;
    kind.closest('section').querySelectorAll('li').forEach(run => {
      run.hidden = Boolean(kind.selectedIndex && run.dataset.kind !== kind.value || result.selectedIndex && run.dataset.result !== result.value);
      count += !run.hidden;
    });
    shown.textContent = count ? `Showing ${count} of ${shown.dataset.total} runs` : 'No runs match these filters. Choose “All” to see every run.';
    const query = new URLSearchParams();
    if (kind.selectedIndex) query.set('kind', kind.value);
    if (result.selectedIndex) query.set('result', result.value);
    history.replaceState(null, '', query.size ? '?' + query : location.pathname);
  };
  kind.onchange = result.onchange = filter;
  // Browsers can restore an earlier choice after going back, without an event.
  addEventListener('pageshow', filter);
}
