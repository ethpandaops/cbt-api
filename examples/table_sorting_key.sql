CREATE TABLE IF NOT EXISTS fct_sorting_key_expression (
    id UInt64 COMMENT 'Primary identifier',
    policy Nullable(String) COMMENT 'Sorts by an expression, since a sorting key cannot be nullable'
)
ENGINE = MergeTree
ORDER BY (id, ifNull(policy, ''))
COMMENT 'Tests a sorting key that holds an expression';
