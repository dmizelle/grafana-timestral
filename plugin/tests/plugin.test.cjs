const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const test = require('node:test');
const rxjs = require('rxjs');

// Execute the shipped AMD bundle against Grafana host APIs.
function harness(sourceOverrides = {}, settings = {}) {
  const loads = [];
  const interpolations = [];
  const backendRequests = [];
  let variable = 'first';
  const source = {
    uid: 'existing-source',
    type: 'generic-metrics',
    meta: { id: 'generic-metrics' },
    applyTemplateVariables: (query, scopedVars, filters) => {
      interpolations.push({ query, scopedVars, filters });
      return { ...query, expression: `resolved(${query.expression})` };
    },
    ...sourceOverrides,
  };
  class DataSourceApi {
    constructor(instanceSettings) {
      Object.assign(this, instanceSettings);
    }
  }
  class DataSourceWithBackend extends DataSourceApi {
    query(request) {
      backendRequests.push(request);
      return rxjs.of({ data: [{ name: 'timestral backend frame' }], state: 'Done' });
    }
  }
  class DataSourcePlugin {
    constructor(DataSourceClass) {
      this.DataSourceClass = DataSourceClass;
    }
    setQueryEditor() {
      return this;
    }
    setConfigEditor() {
      return this;
    }
  }
  const host = {
    '@grafana/data': {
      DataSourceApi,
      DataSourcePlugin,
      LoadingState: { Done: 'Done', Loading: 'Loading', Streaming: 'Streaming' },
    },
    '@grafana/runtime': {
      DataSourceWithBackend,
      getTemplateSrv: () => ({ replace: (text) => text.replace('$testVariable', variable) }),
      getDataSourceSrv: () => ({
        get: async (uid, scopedVars) => {
          loads.push({ uid, scopedVars });
          if (uid !== source.uid) {
            throw new Error('datasource not found');
          }
          return source;
        },
      }),
    },
    '@grafana/ui': {},
    react: {},
    rxjs,
    module: { uri: '/public/plugins/antoinerrr-timestral-datasource/module.js' },
  };
  let artifact;
  vm.runInNewContext(fs.readFileSync(path.join(__dirname, '../dist/module.js'), 'utf8'), {
    define: (dependencies, factory) => {
      artifact = factory(...dependencies.map((name) => host[name]));
    },
    Date,
    URL,
    console,
  });
  const datasource = new artifact.plugin.DataSourceClass({
    uid: 'timestral',
    jsonData: { serviceUrl: 'http://timestral:8000' },
    ...settings,
  });
  const options = (mode = 'forecast', extra = {}) => ({
    requestId: 'panel',
    range: { from: { valueOf: () => 0 }, to: { valueOf: () => 0 } },
    scopedVars: { testVariable: 'dashboard' },
    targets: [
      {
        refId: 'A',
        sourceDatasourceUid: 'existing-source',
        sourceQuery: { refId: 'source', expression: '$testVariable' },
        mode,
        ...extra,
      },
    ],
  });
  return {
    datasource,
    query: (opts) => rxjs.firstValueFrom(datasource.query(opts)),
    options,
    loads,
    interpolations,
    backendRequests,
    source,
    setVariable: (next) => {
      variable = next;
    },
  };
}

test('the default query includes the shared defaults, the quantile setting and an empty source query', () => {
  const h = harness();
  // The bundle runs in a separate vm realm; round-trip through JSON for reference-safe comparison.
  assert.deepEqual(JSON.parse(JSON.stringify(h.datasource.getDefaultQuery())), {
    historyHours: 168,
    stepSeconds: 300,
    predictionLength: 72,
    backtest: true,
    backtestLength: 72,
    mode: 'forecast',
    quantile: 'all',
    sourceQuery: { refId: 'source' },
  });
});

test('queries expand the source query through the source datasource before delegating to the backend', async () => {
  const h = harness();
  const opts = h.options();
  opts.filters = [{ key: 'team', operator: '=', value: 'core' }];
  const rawSourceQuery = opts.targets[0].sourceQuery;
  const result = await h.query(opts);
  assert.equal(h.loads.length, 1);
  assert.equal(h.loads[0].uid, 'existing-source');
  assert.equal(h.loads[0].scopedVars, opts.scopedVars);
  assert.equal(h.interpolations.length, 1);
  assert.equal(h.interpolations[0].query, opts.targets[0].sourceQuery);
  assert.equal(h.interpolations[0].scopedVars, opts.scopedVars);
  assert.equal(h.interpolations[0].filters, opts.filters);
  assert.equal(h.backendRequests.length, 1);
  assert.equal(h.backendRequests[0].requestId, 'panel');
  assert.equal(h.backendRequests[0].range, opts.range);
  const sent = h.backendRequests[0].targets[0];
  assert.equal(sent.refId, 'A');
  assert.equal(sent.sourceQuery.expression, 'resolved($testVariable)');
  assert.equal(opts.targets[0].sourceQuery, rawSourceQuery);
  assert.deepEqual(result.data, [{ name: 'timestral backend frame' }]);
});

test('sources without applyTemplateVariables fall back to template-variable replacement', async () => {
  const h = harness({ applyTemplateVariables: undefined });
  await h.query(h.options());
  assert.equal(h.interpolations.length, 0);
  assert.equal(h.backendRequests[0].targets[0].sourceQuery.expression, 'first');
  h.setVariable('second');
  await h.query(h.options());
  assert.equal(h.backendRequests[1].targets[0].sourceQuery.expression, 'second');
});

test('targets without a source query are delegated without loading a source datasource', async () => {
  const h = harness();
  const opts = h.options();
  delete opts.targets[0].sourceQuery;
  await h.query(opts);
  assert.equal(h.loads.length, 0);
  assert.equal(h.interpolations.length, 0);
  assert.equal(h.backendRequests.length, 1);
  assert.equal(h.backendRequests[0].targets[0].refId, 'A');
});

test('a source datasource that cannot be loaded fails with a per-target error before the backend is called', async () => {
  const h = harness();
  const opts = h.options('forecast', { sourceDatasourceUid: 'missing-source', refId: 'B' });
  await assert.rejects(h.query(opts), /B: Could not load the source datasource/);
  assert.equal(h.backendRequests.length, 0);
});

test('invalid query settings fail before the source or the backend is called', async () => {
  const h = harness();
  for (const [extra, expected] of [
    [{ predictionLength: 2017 }, /1–2016/],
    [{ min: 100, max: 0 }, /lower bound/],
    [{ min: NaN }, /finite numbers/],
    [{ historyHours: 1 }, /64–32,768/],
    [{ historyHours: 100000 }, /64–32,768/],
    [{ historyHours: 8, backtestLength: 72 }, /64 training/],
    [{ stepSeconds: 0 }, /Sample interval/],
    [{ mode: 'backtest', backtest: false }, /Enable historical validation/],
    [{ quantile: 'p99' }, /Choose a supported forecast output/],
  ]) {
    await assert.rejects(h.query(h.options('forecast', extra)), expected);
  }
  assert.equal(h.backendRequests.length, 0);
  assert.equal(h.loads.length, 0);
});

test('valid quantile settings travel to the backend unchanged', async () => {
  const h = harness();
  await h.query(h.options('forecast', { quantile: 'p90' }));
  assert.equal(h.backendRequests[0].targets[0].quantile, 'p90');
  await h.query(h.options('forecast'));
  assert.equal('quantile' in h.backendRequests[1].targets[0], false);
});

test('hidden targets and targets without a source datasource are not sent to the backend', async () => {
  const h = harness();
  const opts = h.options();
  opts.targets.push({
    refId: 'B',
    hide: true,
    sourceDatasourceUid: 'existing-source',
    sourceQuery: { refId: 'source' },
  });
  opts.targets.push({ refId: 'C' });
  await h.query(opts);
  assert.equal(h.backendRequests.length, 1);
  assert.equal(h.backendRequests[0].targets.length, 1);
  assert.equal(h.backendRequests[0].targets[0].refId, 'A');
  assert.equal(h.loads.length, 1);
  const empty = await h.query({ ...opts, targets: opts.targets.slice(1) });
  assert.equal(empty.data.length, 0);
  assert.equal(empty.state, 'Done');
  assert.equal(h.backendRequests.length, 1);
});

test('invalid and credential-bearing service URLs fail without calling the backend', async () => {
  for (const serviceUrl of [
    '',
    'localhost:8000',
    'ftp://timestral',
    'http://user:password@timestral',
    'http://timestral?token=secret',
  ]) {
    const h = harness({}, { jsonData: { serviceUrl } });
    await assert.rejects(h.query(h.options()));
    assert.equal(h.backendRequests.length, 0);
    assert.equal(h.loads.length, 0);
  }
  const unconfigured = harness({}, { jsonData: {} });
  await assert.rejects(unconfigured.query(unconfigured.options()), /Enter the URL/);
  assert.equal(unconfigured.backendRequests.length, 0);
});
