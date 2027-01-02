import { DataSource } from 'types/common/queryBuilder';

import { BaseAutocompleteData } from './queryAutocompleteResponse';

export interface IGetAttributeValuesPayload {
	/** Part of the React Query key only. The API takes the organization from IAM. */
	hostScope?: string;
	dataSource: DataSource;
	aggregateOperator: string;
	aggregateAttribute: string;
	searchText: string;
	attributeKey: string;
	filterAttributeKeyDataType: BaseAutocompleteData['dataType'];
	tagType: BaseAutocompleteData['type'];
}

export interface IAttributeValuesResponse {
	boolAttributeValues: null | string[];
	numberAttributeValues: null | string[];
	stringAttributeValues: null | string[];
}
