import {
  AdHocVariableFilter,
  DataSourceApi,
  DataSourceInstanceSettings,
  DataQueryRequest,
  DataQueryResponse,
  LoadingState,
  ScopedVars,
} from '@grafana/data';
import type { DataQuery } from '@grafana/schema';
import { DataSourceWithBackend, getDataSourceSrv, getTemplateSrv } from '@grafana/runtime';
import { Observable, from, of, switchMap, throwError } from 'rxjs';
import { TimestralOptions, TimestralQuery, queryDefaults } from './types';
import { queryErrors, serviceUrlError } from './validation';

/** The backend runs the forecast, but only the browser can resolve dashboard variables for the source query. */
type InterpolatingSource = DataSourceApi & {
  applyTemplateVariables?: (query: DataQuery, scopedVars: ScopedVars, filters?: AdHocVariableFilter[]) => DataQuery;
};

export class TimestralDataSource extends DataSourceWithBackend<TimestralQuery, TimestralOptions> {
  private readonly serviceUrl?: string;

  constructor(settings: DataSourceInstanceSettings<TimestralOptions>) {
    super(settings);
    this.serviceUrl = settings.jsonData.serviceUrl;
  }

  getDefaultQuery(): Partial<TimestralQuery> {
    return { ...queryDefaults, sourceQuery: { refId: 'source' } };
  }

  query(options: DataQueryRequest<TimestralQuery>): Observable<DataQueryResponse> {
    const targets = options.targets.filter((target) => !target.hide && target.sourceDatasourceUid);
    if (!targets.length) {
      return of({ data: [], state: LoadingState.Done });
    }
    const configurationError = serviceUrlError(this.serviceUrl);
    if (configurationError) {
      return throwError(
        () => new Error(`${configurationError} Open the Timestral datasource settings to configure it.`)
      );
    }
    for (const target of targets) {
      const errors = queryErrors(target);
      if (errors.length) {
        return throwError(() => new Error(`${target.refId}: ${errors.join(' ')}`));
      }
    }
    // Clone the targets so interpolation never writes expanded variables back into the saved dashboard.
    const expanded: DataQueryRequest<TimestralQuery> = {
      ...options,
      targets: targets.map((target) => ({ ...target })),
    };
    return from(this.expandSourceQueries(expanded)).pipe(switchMap(() => super.query(expanded)));
  }

  private async expandSourceQueries(options: DataQueryRequest<TimestralQuery>): Promise<void> {
    for (const target of options.targets) {
      if (!target.sourceQuery) {
        continue;
      }
      let source: InterpolatingSource;
      try {
        source = (await getDataSourceSrv().get(target.sourceDatasourceUid!, options.scopedVars)) as InterpolatingSource;
      } catch {
        throw new Error(
          `${target.refId}: Could not load the source datasource. Check that it exists and that you have access to it.`
        );
      }
      if (typeof source.applyTemplateVariables === 'function') {
        target.sourceQuery = source.applyTemplateVariables(
          target.sourceQuery,
          options.scopedVars,
          options.filters
        ) as TimestralQuery['sourceQuery'];
      } else {
        target.sourceQuery = JSON.parse(
          getTemplateSrv().replace(JSON.stringify(target.sourceQuery), options.scopedVars)
        );
      }
    }
  }
}
