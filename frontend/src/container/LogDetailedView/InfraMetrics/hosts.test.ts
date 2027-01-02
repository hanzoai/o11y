import { prepareQueryRangePayloadV5 } from 'api/v5/queryRange/prepareQueryRangePayloadV5';

import { getHostQueryPayload, hostWidgetInfo } from './constants';

describe('host metrics', () => {
	it.each([false, true])(
		'sends one scoped host gauge per panel with dot metrics = %s',
		(dotted) => {
			const panels = getHostQueryPayload(
				'edge-1.local',
				1710000000,
				1710000600,
				dotted,
			);
			const metrics = [
				'system.cpu.utilization',
				'system.memory.utilization',
				'system.cpu.load_average.15m',
				'system.filesystem.utilization',
			];
			expect(panels).toHaveLength(metrics.length);
			expect(hostWidgetInfo.map((item) => item.yAxisUnit)).toEqual([
				'percentunit',
				'percentunit',
				'',
				'percentunit',
			]);
			panels.forEach((panel, index) => {
				const { queryPayload } = prepareQueryRangePayloadV5(panel);
				const metricName = metrics[index];
				const expression =
					metricName === 'system.filesystem.utilization'
						? "host.name = 'edge-1.local' AND mountpoint = '/'"
						: "host.name = 'edge-1.local'";
				expect(queryPayload).toEqual({
					schemaVersion: 'v1',
					start: 1710000000000,
					end: 1710000600000,
					requestType: 'time_series',
					compositeQuery: {
						queries: [
							{
								type: 'builder_query',
								spec: {
									name: 'A',
									signal: 'metrics',
									source: '',
									stepInterval: 60,
									disabled: false,
									filter: { expression },
									aggregations: [
										{ metricName, timeAggregation: 'avg', spaceAggregation: 'avg' },
									],
								},
							},
						],
					},
					formatOptions: { formatTableResultForUI: false, fillGaps: false },
					variables: {},
				});
			});
		},
	);

	it.each(['', '$host', "a' OR host.name = 'b", 'a\\b', 'a\nb', 'a'.repeat(256)])(
		'does not build a chart for an invalid host %s',
		(name) => {
			expect(getHostQueryPayload(name, 1710000000, 1710000600, true)).toEqual([]);
		},
	);
});
