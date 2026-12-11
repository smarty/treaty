package javascript

// The scripts below run inside a test runner. Each reads its settings from
// the environment: TREATY_COVER_MAP names the JSON map from each
// instrumented file's real path to its copy, TREATY_COVER_DIR the directory
// records go to, one file per process, and TREATY_EVENTS the file outcomes
// are appended to as lines of JSON as they happen.
//
// An event is a test starting (e start) or ending (e end, with s its status,
// d its seconds and o its output), a test file failing to run (e module),
// or an instrumented file loading (e load, with i its index). Each names
// its test file's real path as f and its titles, from the outermost
// describe in, as p.

// coverRuntime is what every runner's setup shares: the counters each
// instrumented file reaches through globalThis.__treatyCover, and start and
// finish, which bracket one test and record every counter that rose
// meanwhile as a line of JSON. A test that ran while another did is marked
// shared. It names nothing from outside, so it runs as a script or a
// module.
const coverRuntime = `const treaty = globalThis.__treaty ??= (() => {
  const fs = process.getBuiltinModule('node:fs')
  const path = process.getBuiltinModule('node:path')
  const env = process.env
  const counters = new Map()
  const active = new Map()
  const write = (file, line) => {
    try { fs.appendFileSync(file, JSON.stringify(line) + '\n') } catch {}
  }

  globalThis.__treatyCover = (file, size) => {
    let each = counters.get(file)
    if (!each) {
      const counts = new Uint32Array(size)
      each = {
        counts,
        H(block) { counts[block]++ },
        D(probe, value) { counts[value ? probe : probe + 1]++; return value },
        I(value, block) { counts[block]++; return value },
        V(probe, value, constant) {
          try {
            if (value < constant) counts[probe]++
            else if (value == constant) counts[probe + 1]++
            else if (value > constant) counts[probe + 2]++
          } catch {}
          return value
        },
      }
      counters.set(file, each)
      if (env.TREATY_EVENTS) write(env.TREATY_EVENTS, { e: 'load', i: file })
    }
    return each
  }

  return {
    event(line) { if (env.TREATY_EVENTS) write(env.TREATY_EVENTS, line) },
    start(key) {
      const before = new Map()
      for (const [file, each] of counters) before.set(file, each.counts.slice())
      for (const other of active.values()) other.shared = true
      active.set(key, { before, shared: active.size > 0 })
    },
    finish(key, file, titles) {
      const run = active.get(key)
      if (!run) return
      active.delete(key)
      const hits = []
      for (const [index, each] of counters) {
        const before = run.before.get(index)
        each.counts.forEach((count, probe) => { if (count > (before ? before[probe] : 0)) hits.push([index, probe]) })
      }
      if (env.TREATY_COVER_DIR) write(path.join(env.TREATY_COVER_DIR, process.pid + '.jsonl'), { f: file, p: titles, s: run.shared, h: hits })
    },
  }
})()
`

// vitestSetup is the setup file a Vitest run adds, which brackets each
// test.
const vitestSetup = `import { beforeEach, afterEach } from 'vitest'
` + coverRuntime + `
const titles = (task) => {
  const names = [task.name]
  for (let suite = task.suite; suite && suite !== task.file && suite.type !== 'module'; suite = suite.suite) names.unshift(suite.name)
  return names
}

beforeEach((context) => { treaty.start(context.task.id) })
afterEach((context) => { treaty.finish(context.task.id, context.task.file.filepath, titles(context.task)) })
`

// vitestReporter is the reporter a Vitest run uses, in Vitest's main
// process, which turns its test cases into events.
const vitestReporter = `const fs = process.getBuiltinModule('node:fs')
const write = (line) => { try { fs.appendFileSync(process.env.TREATY_EVENTS, JSON.stringify(line) + '\n') } catch {} }
const titles = (test) => {
  const names = [test.name]
  for (let parent = test.parent; parent && parent.type === 'suite'; parent = parent.parent) names.unshift(parent.name)
  return names
}
const states = { passed: 'pass', failed: 'fail' }
const text = (errors) => (errors ?? []).map((error) => error.stack || error.message || String(error)).join('\n').slice(0, 32768)

export default class TreatyReporter {
  onTestCaseReady(test) {
    write({ e: 'start', f: test.module.moduleId, p: titles(test) })
  }

  onTestCaseResult(test) {
    const result = test.result()
    write({ e: 'end', f: test.module.moduleId, p: titles(test), s: states[result.state] ?? 'skip', d: (test.diagnostic()?.duration ?? 0) / 1000, o: text(result.errors) })
  }

  onTestModuleEnd(module) {
    const errors = module.errors()
    if (errors.length) write({ e: 'module', f: module.moduleId, o: text(errors) })
  }
}
`

// vitestConfig is the config a Vitest run loads, given the user's config
// file, or none, and the package directory. It adds a plugin that serves
// each instrumented file's copy in its place, the setup file and the
// reporter, and turns off watching and Vitest's own coverage. Projects the
// config declares inline get the plugin and setup file too; those it names
// by path load their own configs, which run as they are.
const vitestConfig = `import fs from 'node:fs'
import path from 'node:path'
%s
const root = %q
const setup = %q
const reporter = %q
const map = JSON.parse(fs.readFileSync(process.env.TREATY_COVER_MAP, 'utf8'))
const real = (file) => { try { return fs.realpathSync(file) } catch { return file } }
const setupReal = real(setup)

const plugin = {
  name: 'treaty-cover',
  enforce: 'pre',
  async resolveId(id, importer) {
    if (id === 'vitest' && importer && real(importer.split('?')[0]) === setupReal) return this.resolve(id, path.join(root, 'package.json'), { skipSelf: true })
  },
  load(id) {
    const entry = map[real(id.split('?')[0])]
    if (entry) return fs.readFileSync(entry.src, 'utf8')
  },
}

export default async (env) => {
  const config = { ...(typeof base === 'function' ? await base(env) : await base) }
  config.root ??= root
  config.plugins = [...(config.plugins ?? []), plugin]
  config.test = {
    ...config.test,
    setupFiles: [...[config.test?.setupFiles ?? []].flat(), setup],
    reporters: [reporter],
    watch: false,
    coverage: { ...config.test?.coverage, enabled: false },
  }
  if (Array.isArray(config.test.projects)) {
    config.test.projects = config.test.projects.map((project) => typeof project !== 'object' || project === null ? project : {
      ...project,
      plugins: [...(project.plugins ?? []), plugin],
      test: { ...project.test, setupFiles: [...[project.test?.setupFiles ?? []].flat(), setup] },
    })
  }
  return config
}
`

// jestSetup is the setup file a Jest run adds after its environment, which
// brackets each test, naming it by jest-circus's state, whose symbol is
// private from Jest 30, or else by the name Jest gives it.
const jestSetup = coverRuntime + `
const titles = () => {
  const names = []
  const symbol = Object.getOwnPropertySymbols(globalThis).find((each) => each.description === 'JEST_STATE_SYMBOL')
  const state = symbol && globalThis[symbol]
  for (let test = state && state.currentlyRunningTest; test && test.parent; test = test.parent) names.unshift(test.name)
  return names.length ? names : [expect.getState().currentTestName]
}
let count = 0
let current

beforeEach(() => { current = ++count; treaty.start(current) })
afterEach(() => { treaty.finish(current, expect.getState().testPath, titles()) })
`

// jestReporter is the reporter a Jest run uses, in Jest's main process,
// which turns its test cases into events.
const jestReporter = `const fs = require('node:fs')
const write = (line) => { try { fs.appendFileSync(process.env.TREATY_EVENTS, JSON.stringify(line) + '\n') } catch {} }
const states = { passed: 'pass', failed: 'fail' }

module.exports = class TreatyReporter {
  onTestCaseStart(test, info) {
    write({ e: 'start', f: test.path, p: [...info.ancestorTitles, info.title] })
  }

  onTestCaseResult(test, result) {
    write({ e: 'end', f: test.path, p: [...result.ancestorTitles, result.title], s: states[result.status] ?? 'skip', d: (result.duration ?? 0) / 1000, o: result.failureMessages.join('\n').slice(0, 32768) })
  }

  onTestFileResult(test, result) {
    const error = result.testExecError
    if (error) write({ e: 'module', f: test.path, o: String(error.stack || error.message || error).slice(0, 32768) })
  }

  getLastError() {}
}
`

// jestTransform wraps a project's own transformer, or none, so it is given
// each instrumented file's copy in place of the file.
const jestTransform = `const fs = require('node:fs')
const { createRequire } = require('node:module')
const map = JSON.parse(fs.readFileSync(process.env.TREATY_COVER_MAP, 'utf8'))
const swap = (src, file) => {
  let real = file
  try { real = fs.realpathSync(file) } catch {}
  const entry = map[real]
  return entry ? fs.readFileSync(entry.src, 'utf8') : src
}

module.exports = {
  createTransformer(options) {
    let inner = null
    if (options.inner) {
      inner = createRequire(options.root + '/package.json')(options.inner)
      inner = inner.default ?? inner
      if (inner.createTransformer) inner = inner.createTransformer(options.innerOptions)
    }

    return {
      canInstrument: false,
      process(src, file, settings) {
        const code = swap(src, file)
        return inner ? inner.process(code, file, settings) : { code }
      },
      processAsync: inner && inner.processAsync ? (src, file, settings) => inner.processAsync(swap(src, file), file, settings) : undefined,
    }
  },
}
`

// jestConfig is the config a Jest run loads, given the package directory
// and the paths of the transform, setup file and reporter. It reads the
// project's own config as Jest would, then wraps each of its transformers,
// Babel's by default, and adds the setup file and reporter. ts-jest's type
// checks are off, since counting a condition hides the narrowing it does.
const jestConfig = `const { createRequire } = require('node:module')
const root = %q
const transform = %q
const setup = %q
const reporter = %q

module.exports = async () => {
  const load = createRequire(root + '/package.json')
  const jestConfig = load(load.resolve('jest-config', { paths: [load.resolve('jest')] }))
  const { config } = await jestConfig.readInitialOptions(undefined, { packageRootOrConfig: root })
  let own = config.transform
  if (!own && config.preset) {
    for (const name of [config.preset + '/jest-preset', config.preset]) {
      try { own = load(name).transform; break } catch {}
    }
  }

  const entries = Object.entries(own ?? { '\\.[jt]sx?$': 'babel-jest' })
  entries.push(['\\.[cm]?[jt]sx?$', null])
  config.transform = Object.fromEntries(entries.map(([pattern, value]) => {
    const [inner, innerOptions = {}] = Array.isArray(value) ? value : [value]
    const options = typeof inner === 'string' && inner.includes('ts-jest') ? { ...innerOptions, diagnostics: false } : innerOptions
    return [pattern, [transform, { root, inner, innerOptions: options }]]
  }))
  config.rootDir ??= root
  config.setupFilesAfterEnv = [...(config.setupFilesAfterEnv ?? []), setup]
  config.reporters = [reporter]
  config.collectCoverage = false
  config.watch = false
  config.watchAll = false
  return config
}
`

// nodeHook is the module a node:test run imports first in each test
// process. It serves each instrumented file's copy in its place, through
// Node's synchronous module hooks, and brackets each test.
const nodeHook = `import { registerHooks } from 'node:module'
import { beforeEach, afterEach } from 'node:test'
import fs from 'node:fs'
import { fileURLToPath } from 'node:url'
` + coverRuntime + `
const map = JSON.parse(fs.readFileSync(process.env.TREATY_COVER_MAP, 'utf8'))
if (registerHooks) {
  registerHooks({
    load(url, context, nextLoad) {
      const result = nextLoad(url, context)
      if (!url.startsWith('file:')) return result
      let real
      try { real = fs.realpathSync(fileURLToPath(url)) } catch { return result }
      const entry = map[real]
      return entry ? { ...result, source: fs.readFileSync(entry.src, 'utf8') } : result
    },
  })
}

beforeEach((context) => { treaty.start(context) })
afterEach((context) => { treaty.finish(context, context.filePath ?? process.argv[1], context.fullName.split(' > ')) })
`

// nodeReporter is the reporter a node:test run uses, in its main process,
// which turns its tests into events. A file that cannot run fails as a
// test named for the file, with why in what it printed.
const nodeReporter = `import fs from 'node:fs'
import path from 'node:path'
import { inspect } from 'node:util'

const write = (line) => { try { fs.appendFileSync(process.env.TREATY_EVENTS, JSON.stringify(line) + '\n') } catch {} }
const real = (file) => { try { return fs.realpathSync(file) } catch { return file } }

export default async function* reporter(source) {
  const stacks = new Map()
  const printed = new Map()
  for await (const { type, data } of source) {
    if (type === 'test:stderr' || type === 'test:stdout') {
      if (data.file) printed.set(real(data.file), ((printed.get(real(data.file)) ?? '') + data.message).slice(-32768))
      continue
    }

    if (type !== 'test:start' && type !== 'test:pass' && type !== 'test:fail') continue
    const file = data.file ? real(data.file) : ''
    const stack = stacks.get(file) ?? []
    stacks.set(file, stack)
    stack.length = data.nesting
    stack.push(data.name)
    const titles = [...stack]
    if (type === 'test:start') {
      write({ e: 'start', f: file, p: titles })
      continue
    }

    const error = data.details?.error
    const output = error ? inspect(error.cause ?? error, { depth: 4 }).slice(0, 32768) : ''
    if (data.nesting === 0 && file && path.resolve(data.name) === path.resolve(data.file)) {
      if (type === 'test:fail') write({ e: 'module', f: file, o: [output, printed.get(file) ?? ''].join('\n').trim().slice(-32768) })
      continue
    }

    if (data.details?.type === 'suite') continue
    const status = type === 'test:fail' ? 'fail' : data.skip || data.todo ? 'skip' : 'pass'
    write({ e: 'end', f: file, p: titles, s: status, d: (data.details?.duration_ms ?? 0) / 1000, o: output })
  }
}
`

// parseCheck reads the run's map and prints, one per line, each original
// that parses while its instrumented copy does not, with why. TypeScript
// is checked once its types are stripped; a file Node cannot read, such as
// one holding JSX, is not checked.
const parseCheck = `import fs from 'node:fs'
import vm from 'node:vm'
import * as nodeModule from 'node:module'

const parse = (code, file) => {
  try {
    if (/\.[mc]?ts$/.test(file)) {
      if (!nodeModule.stripTypeScriptTypes) return 'unchecked'
      code = nodeModule.stripTypeScriptTypes(code, { mode: 'strip' })
    }
  } catch (error) {
    return error.message
  }

  try {
    new vm.SourceTextModule(code, { identifier: file })
    return ''
  } catch (error) {
    try {
      new vm.Script('(function (exports, require, module, __filename, __dirname) {' + code + '\n})', { filename: file })
      return ''
    } catch {
      return error.message
    }
  }
}

const map = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'))
for (const [original, entry] of Object.entries(map)) {
  if (parse(fs.readFileSync(original, 'utf8'), original)) continue
  const why = parse(fs.readFileSync(entry.src, 'utf8'), original)
  if (why) console.log(JSON.stringify({ f: original, o: why }))
}
`
