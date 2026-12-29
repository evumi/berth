import { entries, invalid, scalar, type JSONScalar } from './json.js';

export type SQLValue = string | number | null;
export type Filter = { [field: string]: unknown };
export type Sort = { [field: string]: 1 | -1 };
export type Fragment = { sql: string; args: SQLValue[] };

export function path(field: string): string {
  if (field.length > 256 || field.split('.').length > 16 || !/^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$/.test(field)) invalid('Invalid object field path');
  return '$.' + field.split('.').map(p => `"${p}"`).join('.');
}

// Paths are validated identifiers, never caller-supplied SQL. Keeping their literal
// representation identical lets SQLite use expression indexes for these predicates.
export function valueSQL(field: string): string {
  return field === '_id' ? 'id' : `json_extract(data, '${path(field)}')`;
}
export function typeSQL(field: string): string {
  return field === '_id' ? "'text'" : `json_type(data, '${path(field)}')`;
}

function comparison(field: string, operator: string, value: unknown): Fragment {
  scalar(value);
  const type = typeSQL(field), expr = valueSQL(field);
  if (operator !== '=' && (value === null || typeof value === 'boolean')) invalid('Range comparisons require a number or string');
  if (value === null) return { sql: `${type} = 'null'`, args: [] };
  if (typeof value === 'boolean') return { sql: `${type} = '${value ? 'true' : 'false'}'`, args: [] };
  const guard = typeof value === 'number' ? `${type} IN ('integer', 'real')` : `${type} = 'text'`;
  return { sql: `(${guard} AND ${expr} ${operator} ?)`, args: [value] };
}

export function compileFilter(filter: Filter = {}): Fragment {
  let conditions = 0;
  const walk = (input: unknown, depth: number): Fragment => {
    if (depth > 10) invalid('Filter nesting exceeds 10 levels');
    const parts: string[] = [], args: SQLValue[] = [];
    const append = (f: Fragment) => { parts.push(`(${f.sql})`); args.push(...f.args); };
    for (const [field, condition] of entries(input, 'filter')) {
      if (++conditions > 64) invalid('Filter exceeds 64 conditions');
      if (field === '$and' || field === '$or') {
        if (!Array.isArray(condition) || !condition.length || condition.length > 64) invalid('Logical filters require 1 to 64 child filters');
        const children = condition.map(child => walk(child, depth + 1));
        append({ sql: children.map(c => `(${c.sql})`).join(field === '$and' ? ' AND ' : ' OR '), args: children.flatMap(c => c.args) });
        continue;
      }
      path(field);
      if (condition === null || typeof condition !== 'object') {
        append(comparison(field, '=', condition));
        continue;
      }
      const operators = entries(condition, 'field operators');
      if (!operators.length) invalid('Field operators must not be empty');
      for (const [operator, operand] of operators) {
        if (++conditions > 64) invalid('Filter exceeds 64 conditions');
        if (operator === '$exists') {
          if (typeof operand !== 'boolean') invalid('$exists requires a boolean');
          append({ sql: `${typeSQL(field)} IS ${operand ? 'NOT ' : ''}NULL`, args: [] });
        } else if (operator === '$in') {
          if (!Array.isArray(operand) || operand.length > 100) invalid('$in requires at most 100 scalar values');
          if (operand.length === 0) {
            append({ sql: '0', args: [] });
          } else {
            const strings: string[] = [];
            const numbers: number[] = [];
            let hasNull = false, hasTrue = false, hasFalse = false;
            for (const v of operand) {
              scalar(v);
              if (v === null) hasNull = true;
              else if (v === true) hasTrue = true;
              else if (v === false) hasFalse = true;
              else if (typeof v === 'string') strings.push(v);
              else numbers.push(v);
            }
            const type = typeSQL(field), expr = valueSQL(field);
            const clauses: string[] = [], inArgs: SQLValue[] = [];
            if (hasNull) clauses.push(`(${type} = 'null')`);
            if (hasTrue) clauses.push(`(${type} = 'true')`);
            if (hasFalse) clauses.push(`(${type} = 'false')`);
            if (strings.length === 1) {
              clauses.push(`(${type} = 'text' AND ${expr} = ?)`);
              inArgs.push(strings[0]!);
            } else if (strings.length > 1) {
              clauses.push(`(${type} = 'text' AND ${expr} IN (${strings.map(() => '?').join(', ')}))`);
              inArgs.push(...strings);
            }
            if (numbers.length === 1) {
              clauses.push(`(${type} IN ('integer', 'real') AND ${expr} = ?)`);
              inArgs.push(numbers[0]!);
            } else if (numbers.length > 1) {
              clauses.push(`(${type} IN ('integer', 'real') AND ${expr} IN (${numbers.map(() => '?').join(', ')}))`);
              inArgs.push(...numbers);
            }
            append({ sql: clauses.join(' OR '), args: inArgs });
          }
        } else if (operator === '$ne') {
          const equal = comparison(field, '=', operand);
          append({ sql: `NOT coalesce((${equal.sql}), 0)`, args: equal.args });
        } else {
          const sqlOperator = ({ $eq: '=', $gt: '>', $gte: '>=', $lt: '<', $lte: '<=' } as Record<string, string>)[operator];
          if (!sqlOperator) invalid('Unsupported query operator');
          append(comparison(field, sqlOperator, operand));
        }
      }
    }
    return { sql: parts.length ? parts.join(' AND ') : '1', args };
  };
  return walk(filter, 0);
}

export function sortFields(sort: Sort): [string, 1 | -1][] {
  const fields = entries(sort, 'sort');
  if (!fields.length || fields.length > 4) invalid('Sort/index requires 1 to 4 fields');
  return fields.map(([field, order]) => {
    path(field);
    if (order !== 1 && order !== -1) invalid('Sort direction must be 1 or -1');
    return [field, order];
  });
}

export function compileSort(sort: Sort): string {
  const fields = sortFields(sort);
  if (!fields.some(([field]) => field === '_id')) fields.push(['_id', 1]);
  return fields.map(([field, order]) => `${valueSQL(field)} ${order === 1 ? 'ASC' : 'DESC'}`).join(', ');
}
