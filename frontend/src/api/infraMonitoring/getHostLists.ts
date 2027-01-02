import axios from 'api';
import { ErrorResponseHandler } from 'api/ErrorResponseHandler';
import { AxiosError } from 'axios';
import { ErrorResponse, SuccessResponse } from 'types/api';
import { BaseAutocompleteData } from 'types/api/queryBuilder/queryAutocompleteResponse';
import { TagFilter } from 'types/api/queryBuilder/queryBuilderData';

export interface HostListPayload {
	filters: TagFilter;
	groupBy: BaseAutocompleteData[];
	offset?: number;
	limit?: number;
	orderBy?: {
		columnName: string;
		order: 'asc' | 'desc';
	} | null;
	start?: number;
	end?: number;
}

export interface HostData {
	hostName: string;
	active: boolean;
	os: string;
	/** Present when the list API returns grouped rows or extra resource attributes. */
	meta?: Record<string, string>;
	cpu: number;
	memory: number;
	wait: number;
	diskUsage: number;
	load15: number;
}

export interface HostListResponse {
	status: string;
	data: {
		type: string;
		records: HostData[];
		clusterNames: string[] | null;
		nodeNames: string[] | null;
		total: number;
		sentAnyHostMetricsData: boolean;
		isSendingK8SAgentMetrics: boolean;
		endTimeBeforeRetention: boolean;
	};
}

export const getHostLists = async (
	props: HostListPayload,
	signal?: AbortSignal,
	headers?: Record<string, string>,
): Promise<SuccessResponse<HostListResponse> | ErrorResponse> => {
	try {
		const response = await axios.post('/hosts/list', props, {
			signal,
			headers,
		});

		return {
			statusCode: 200,
			error: null,
			message: 'Success',
			payload: response.data,
			params: props,
		};
	} catch (error) {
		return ErrorResponseHandler(error as AxiosError);
	}
};
