// Many random lives of a session against the mod (hooks/lives.ts), longer than the tests' run has time for:
//   LIVES=2000 SEED=1 node claude-mod/lives.mjs     how many lives fail, and how
//   LIFE=17 node claude-mod/lives.mjs               life 17 cut down to what fails it, told minute by minute
//   ONLY=limit,reload                               only these troubles; HOURS=8 the day's length; KIND=lost the fault to cut down to;
//                                                   MOD=old.ts another copy of the module, to compare on the same lives
import { born, live, shorten } from './hooks/lives.ts'

const { LIVES = '300', SEED = '1', LIFE, ONLY, HOURS = '8', KIND, MOD = './hooks/register.ts' } = process.env
const { register } = await import(MOD)
const only = ONLY ? ONLY.split(',') : undefined, hours = Number(HOURS)
const kindOf = f => f.slice(0, f.indexOf(':'))

if (LIFE !== undefined) {
  const life = born(Number(LIFE), only, hours), { faults } = await live(life, register)
  const kind = KIND || faults.map(kindOf)[0]
  if (!faults.some(f => kindOf(f) === kind)) console.log('it does not fail')
  else {
    const short = await shorten(life, register, kind)
    await live(short, register, line => console.log(line))
    console.log(JSON.stringify(short.acts))
  }
} else {
  const by = {}, sum = { runs: {}, toAgents: 0, toMain: 0, turns: 0, wasted: 0, events: 0, sends: 0 }
  let failed = 0
  for (let seed = Number(SEED); seed < Number(SEED) + Number(LIVES); seed++) {
    const v = await live(born(seed, only, hours), register), kinds = new Set(v.faults.map(kindOf))
    if (kinds.size > 0) failed++
    for (const k of kinds) (by[k] ??= []).push(seed)
    for (const [k, n] of Object.entries(v.runs)) sum.runs[k] = (sum.runs[k] ?? 0) + n
    for (const k of ['toAgents', 'toMain', 'turns', 'wasted', 'events', 'sends']) sum[k] += v[k]
  }
  console.log(`${failed} of ${LIVES} lives failed`)
  for (const [k, seeds] of Object.entries(by)) console.log(`  ${k}: ${seeds.length} (${seeds.slice(0, 8).join(', ')}${seeds.length > 8 ? ', …' : ''})`)
  const per = n => Math.round(n / Number(LIVES) * 10) / 10
  console.log('a life:', JSON.stringify({ ...Object.fromEntries(Object.entries(sum).filter(([k]) => k !== 'runs').map(([k, n]) => [k, per(n)])), crew: per(Object.values(sum.runs).reduce((a, b) => a + b, 0)), ...Object.fromEntries(Object.entries(sum.runs).map(([k, n]) => [k, per(n)])) }))
}
