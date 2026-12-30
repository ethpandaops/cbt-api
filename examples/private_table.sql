CREATE TABLE IF NOT EXISTS fct_example_private (
    id UInt64 COMMENT 'Primary identifier',
    value String COMMENT 'Example value'
) ENGINE = MergeTree()
ORDER BY id
COMMENT 'Example table that needs a token';
