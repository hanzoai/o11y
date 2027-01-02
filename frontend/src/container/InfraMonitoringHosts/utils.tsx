import { Color } from 'constants/designTokens';
import { Tooltip, Typography } from 'antd';
import { HostListPayload } from 'api/infraMonitoring/getHostLists';
import {
	FiltersType,
	IQuickFiltersConfig,
} from 'components/QuickFilters/types';
import { TriangleAlert } from 'components/ui/icons';
import { DataTypes } from 'types/api/queryBuilder/queryAutocompleteResponse';
import { DataSource } from 'types/common/queryBuilder';

const HOSTNAME_DOCS_URL =
	'https://o11y.hanzo.ai/docs/infrastructure-monitoring/hostmetrics/#host-name-is-blankempty';

export function HostnameCell({
	hostName,
}: {
	hostName?: string | null;
}): React.ReactElement {
	const isEmpty = !hostName || !hostName.trim();
	if (!isEmpty) {
		return <div className="hostname-column-value">{hostName}</div>;
	}
	return (
		<div className="hostname-cell-missing">
			<Typography.Text color="muted" className="hostname-cell-placeholder">
				-
			</Typography.Text>
			<Tooltip
				title={
					<div>
						Missing host.name metadata.
						<br />
						<a
							href={HOSTNAME_DOCS_URL}
							target="_blank"
							rel="noopener noreferrer"
							onClick={(e): void => e.stopPropagation()}
						>
							Learn how to configure →
						</a>
					</div>
				}
				trigger={['hover', 'focus']}
			>
				<span
					className="hostname-cell-warning-icon"
					tabIndex={0}
					role="img"
					aria-label="Missing host.name metadata"
					onClick={(e): void => e.stopPropagation()}
					onKeyDown={(e): void => {
						if (e.key === 'Enter' || e.key === ' ') {
							e.stopPropagation();
						}
					}}
				>
					<TriangleAlert size={14} color={Color.BG_CHERRY_500} />
				</span>
			</Tooltip>
		</div>
	);
}

export const getHostListsQuery = (): HostListPayload => ({
	filters: {
		items: [],
		op: 'and',
	},
	groupBy: [],
	orderBy: { columnName: 'cpu', order: 'desc' },
});

export function getHostsQuickFiltersConfig(hostScope: string): IQuickFiltersConfig[] {
	return [
		{ title: 'Host Name', key: 'host.name' },
		{ title: 'OS Type', key: 'os.type' },
		{ title: 'Environment', key: 'deployment.environment' },
	].map(({ title, key }) => ({
		hostScope,
		type: FiltersType.CHECKBOX,
		title,
		attributeKey: { key, dataType: DataTypes.String, type: 'resource' },
		aggregateOperator: 'noop',
		aggregateAttribute: 'system.cpu.load_average.15m',
		dataSource: DataSource.METRICS,
		defaultOpen: true,
	}));
}
