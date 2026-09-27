// The CI job selector: step 3 of the wizard and the CI jobs tab of a repo.
// Tick rules (docs/console/CONTRACT.md, "Step 3"):
//   lantern          tickable, ticked by default
//   hosted           tickable; ticking shows the one-line change; UI state only
//   unserved/elsewhere/deploy  not tickable; choose "served elsewhere"
//                    (spec.ignoreJobs) or "remind me later"
//   unresolved       a warning
// Saving writes jobs.run (ticked lantern keys), jobs.known (all lantern keys)
// and jobs.newJobs.
import { h, richText, uid } from './dom.js';
import { pill } from './ui.js';
import { plural } from './format.js';

const CHOICE_CLASSES = new Set(['unserved', 'elsewhere', 'ignored']);

export function jobKind(j) {
  if (j.deploy || CHOICE_CLASSES.has(j.class)) return 'choice';
  if (j.class === 'lantern') return 'lantern';
  if (j.class === 'hosted') return 'hosted';
  return 'unresolved';
}

function ignoredBy(list, key) {
  const file = key.split(':')[0];
  return (list || []).some((e) => e === key || e === `${file}:*`);
}

function runsOnText(j) {
  const r = j.runsOn || [];
  if (r.length === 1) return r[0];
  return `[${r.join(', ')}]`;
}

function triggersText(t) {
  return t && t.length ? `on ${t.join(', ')}` : '';
}

// createJobSelector({jobs, run, known, newJobs, ignoreJobs, newKeys,
//   defaultChoice: 'elsewhere'|'later', hostedTicked: Set, onChange})
export function createJobSelector(opts) {
  const jobs = opts.jobs || [];
  const run = new Set(opts.run || []);
  const known = new Set(opts.known || []);
  const legacy = run.size === 0 && known.size === 0;
  const auto = (opts.newJobs || 'auto') !== 'manual';
  const newKeys = new Set(opts.newKeys || []);
  const ignore = opts.ignoreJobs || [];

  const ticked = new Set();
  const hostedTicked = new Set(opts.hostedTicked || []);
  const choice = new Map();
  for (const j of jobs) {
    const kind = jobKind(j);
    if (kind === 'lantern') {
      if (legacy || run.has(j.key) || (!known.has(j.key) && auto)) ticked.add(j.key);
    } else if (kind === 'choice') {
      choice.set(j.key, j.class === 'ignored' || ignoredBy(ignore, j.key) ? 'elsewhere' : (opts.defaultChoice || 'elsewhere'));
    }
  }
  const initialChoice = new Map(choice);

  const changed = () => opts.onChange && opts.onChange(api.counts());

  // group by workflow, keeping first-seen order
  const groups = new Map();
  for (const j of jobs) {
    if (!groups.has(j.workflow)) groups.set(j.workflow, []);
    groups.get(j.workflow).push(j);
  }

  const el = h('div');
  if (!jobs.length) {
    el.appendChild(h('div.card.state', h('h3.title-sm', { text: 'No jobs found' }),
      h('p', { text: 'Lantern found no jobs in .github/workflows. Check the Contents permission, then run the checks again.' })));
  }
  for (const [wf, list] of groups) {
    const section = h('section.wf', { 'aria-label': wf },
      h('header', h('span.mono', { text: wf }), h('span.help', { text: triggersText(list[0].triggers) })));
    for (const j of list) section.appendChild(renderJob(j));
    el.appendChild(section);
  }

  function nameOf(j) {
    return j.name || j.jobID;
  }

  function badges(j, main) {
    return h('span.badges', newKeys.has(j.key) ? pill('New', 'st-new') : null, main);
  }

  function renderJob(j) {
    const kind = jobKind(j);
    const id = uid('job');
    const idText = j.name && j.name !== j.jobID ? h('span.help', { text: ` ${j.jobID}` }) : null;
    if (kind === 'lantern') {
      const cb = h('input', { type: 'checkbox', id, checked: ticked.has(j.key), dataset: { key: j.key } });
      cb.addEventListener('change', () => {
        if (cb.checked) ticked.add(j.key); else ticked.delete(j.key);
        changed();
      });
      return h('label.job', { for: id }, cb,
        h('div', h('span.jn', { text: nameOf(j) }), idText,
          h('div.jd', h('code', { text: runsOnText(j) }), j.message ? ` · ${j.message}` : '')),
        badges(j, pill('Compatible', 'st-ready')));
    }
    if (kind === 'hosted') {
      const cb = h('input', { type: 'checkbox', id, checked: hostedTicked.has(j.key) });
      const extra = h('div', { hidden: !hostedTicked.has(j.key) },
        j.snippet ? h('pre.yaml.snippet', { text: j.snippet }) : null,
        h('div.jd', { text: 'Until you commit it, the job keeps running on GitHub. Nothing breaks.' }));
      // Selecting the snippet text must not toggle the checkbox.
      extra.addEventListener('click', (e) => e.preventDefault());
      cb.addEventListener('change', () => {
        if (cb.checked) hostedTicked.add(j.key); else hostedTicked.delete(j.key);
        extra.hidden = !cb.checked;
        changed();
      });
      return h('label.job', { for: id }, cb,
        h('div', h('span.jn', { text: nameOf(j) }), idText,
          h('div.jd', h('code', { text: runsOnText(j) }), ' · ',
            j.message || "runs on GitHub's machines today.",
            ' Tick it to get the one-line change to commit.'),
          extra),
        badges(j, pill('GitHub-hosted', 'st-hosted')));
    }
    if (kind === 'choice') {
      const name = uid('choice');
      const mk = (val, text) => {
        const r = h('input', { type: 'radio', name, value: val, checked: choice.get(j.key) === val });
        r.addEventListener('change', () => { if (r.checked) { choice.set(j.key, val); changed(); } });
        return h('label', r, text);
      };
      const main = j.class === 'unserved' ? pill('No runner', 'st-attn')
        : j.class === 'unresolved' ? pill('Unresolved', 'st-warn')
          : j.class === 'ignored' ? pill('Handled elsewhere', 'st-hosted')
            : j.class === 'elsewhere' ? pill('Runs elsewhere', 'st-hosted')
              : pill('Deploy job', 'st-warn');
      const why = j.deploy ? ' Lantern never runs deploy jobs.' : '';
      return h('div.job.disabled',
        h('input', { type: 'checkbox', disabled: true, 'aria-label': `${nameOf(j)} is not selectable` }),
        h('div', h('span.jn', { text: nameOf(j) }), idText,
          h('div.jd', h('code', { text: runsOnText(j) }), ' · ', richText(j.message || ''), why),
          j.fix ? h('div.jd', richText(j.fix)) : null,
          h('div.fix', { role: 'radiogroup', 'aria-label': `What to do with ${nameOf(j)}` },
            h('b', { text: 'Choose: ' }),
            mk('elsewhere', j.deploy ? ' served by a deploy runner elsewhere' : ' served by a runner elsewhere'),
            mk('later', ' remind me later'))),
        badges(j, main));
    }
    // unresolved
    return h('div.job.disabled',
      h('input', { type: 'checkbox', disabled: true, 'aria-label': `${nameOf(j)} is not selectable` }),
      h('div', h('span.jn', { text: nameOf(j) }), idText,
        h('div.jd', h('code', { text: runsOnText(j) }), ' · ', richText(j.message || 'Lantern could not work out where this job runs.')),
        j.fix ? h('div.fix', h('b', { text: 'Fix: ' }), richText(j.fix)) : null),
      badges(j, pill('Unresolved', 'st-warn')));
  }

  const api = {
    el,
    // run: ticked lantern keys in page order; known: every lantern key.
    jobsSpec(newJobsPolicy) {
      const lanternKeys = jobs.filter((j) => j.class === 'lantern').map((j) => j.key);
      return {
        newJobs: newJobsPolicy || 'auto',
        run: jobs.filter((j) => jobKind(j) === 'lantern' && ticked.has(j.key)).map((j) => j.key),
        known: lanternKeys,
      };
    },
    // mergeIgnore returns the new spec.ignoreJobs given the existing list.
    mergeIgnore(existing) {
      const out = [...(existing || [])];
      for (const [k, v] of choice) {
        const i = out.indexOf(k);
        if (v === 'elsewhere' && !ignoredBy(out, k)) out.push(k);
        if (v === 'later' && i >= 0) out.splice(i, 1);
      }
      return out;
    },
    ignoreChanged() {
      for (const [k, v] of choice) if (initialChoice.get(k) !== v) return true;
      return false;
    },
    selected() {
      return jobs.filter((j) => jobKind(j) === 'lantern' && ticked.has(j.key));
    },
    elsewhere() {
      return jobs.filter((j) => choice.get(j.key) === 'elsewhere');
    },
    hosted() {
      return jobs.filter((j) => jobKind(j) === 'hosted' && hostedTicked.has(j.key));
    },
    hostedTicked() {
      return new Set(hostedTicked);
    },
    counts() {
      const hostedAll = jobs.filter((j) => jobKind(j) === 'hosted').length;
      return {
        onLantern: api.selected().length,
        compatible: jobs.filter((j) => jobKind(j) === 'lantern').length,
        stayGitHub: hostedAll - hostedTicked.size,
        moving: hostedTicked.size,
        elsewhere: api.elsewhere().length,
        later: [...choice.values()].filter((v) => v === 'later').length,
        unresolved: jobs.filter((j) => jobKind(j) === 'unresolved').length,
      };
    },
  };
  return api;
}

// summaryParts renders the sticky summary bar text.
export function summaryParts(c) {
  const parts = [h('span', h('b', { text: plural(c.onLantern, 'job') }), ' will run on Lantern')];
  if (c.moving) parts.push(h('span', { text: `${c.moving} to move after you commit the change` }));
  if (c.stayGitHub) parts.push(h('span', { text: `${c.stayGitHub} stay on GitHub` }));
  if (c.elsewhere) parts.push(h('span', { text: `${plural(c.elsewhere, 'job')} handled elsewhere` }));
  if (c.later) parts.push(h('span', { text: `${c.later} to decide later` }));
  return parts;
}

export function jobLabel(j) {
  return `${j.workflow.replace(/\.ya?ml$/, '')} › ${j.name || j.jobID}`;
}

// newJobsCard: the radio pair for jobs added later. Returns {el, value()}.
export function newJobsCard(initial = 'auto', onChange) {
  const name = uid('nj');
  const mk = (val, text, extra) => {
    const r = h('input', { type: 'radio', name, value: val, checked: initial === val });
    r.addEventListener('change', () => onChange && onChange(val));
    return h('label.radio-row', r, h('span.radio-text', text, extra ? [' ', extra] : null));
  };
  const el = h('div.card.stack',
    h('h3.title-sm', { text: 'When a new job appears later' }),
    h('p.body-sm', { text: 'If someone adds a job to a workflow after today:' }),
    h('div.stack.s8', { role: 'radiogroup', 'aria-label': 'New jobs' },
      mk('auto', 'Run it on Lantern automatically if its labels match', pill('Default', 'st-ready')),
      mk('manual', 'Wait until I tick it here')),
    h('span.help', { text: 'New jobs show a "New" badge on the repository page either way.' }));
  return {
    el,
    value() {
      const c = el.querySelector(`input[name="${name}"]:checked`);
      return c ? c.value : 'auto';
    },
  };
}
