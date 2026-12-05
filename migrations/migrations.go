// Package migrations creates Pulse's tables, which take Laravel Pulse's names
// and columns, so a PHP and a Go application can share them.
package migrations

import (
	"context"

	"go.laravel.com/db"
	"go.laravel.com/schema"
)

// All are Pulse's migrations, named as the PHP package's.
var All = []db.Migration{
	{Name: "2023_06_07_000001_create_pulse_tables", Run: createPulseTables},
}

// keyHash adds key_hash: a generated md5(key) on MySQL, MariaDB and
// PostgreSQL, and a plain column that Pulse fills on SQLite, as in PHP.
func keyHash(table *schema.Blueprint, dialect db.Dialect) {
	switch dialect {
	case db.MySQL, db.MariaDB:
		table.Char("key_hash").Length(16).Charset("binary").VirtualAs("unhex(md5(`key`))")
	case db.Postgres:
		table.UUID("key_hash").StoredAs(`md5("key")::uuid`)
	default:
		table.String("key_hash")
	}
}

func createPulseTables(ctx context.Context) error {
	dialect := db.From(ctx).Dialect()

	err := schema.Create(ctx, "pulse_values", func(table *schema.Blueprint) {
		table.ID()
		table.Integer("timestamp").Unsigned()
		table.String("type")
		table.MediumText("key")
		keyHash(table, dialect)
		table.MediumText("value")

		table.Index("timestamp")         // For trimming...
		table.Index("type")              // For fast lookups and purging...
		table.Unique("type", "key_hash") // For data integrity and upserts...
	})
	if err != nil {
		return err
	}

	err = schema.Create(ctx, "pulse_entries", func(table *schema.Blueprint) {
		table.ID()
		table.Integer("timestamp").Unsigned()
		table.String("type")
		table.MediumText("key")
		keyHash(table, dialect)
		table.BigInteger("value").Nullable()

		table.Index("timestamp")                              // For trimming...
		table.Index("type")                                   // For purging...
		table.Index("key_hash")                               // For mapping...
		table.Index("timestamp", "type", "key_hash", "value") // For aggregate queries...
	})
	if err != nil {
		return err
	}

	return schema.Create(ctx, "pulse_aggregates", func(table *schema.Blueprint) {
		table.ID()
		table.Integer("bucket").Unsigned()
		table.MediumInteger("period").Unsigned()
		table.String("type")
		table.MediumText("key")
		keyHash(table, dialect)
		table.String("aggregate")
		table.Decimal("value", 20, 2)
		table.Integer("count").Unsigned().Nullable()

		table.Unique("bucket", "period", "type", "aggregate", "key_hash") // Force "on duplicate update"...
		table.Index("period", "bucket")                                   // For trimming...
		table.Index("type")                                               // For purging...
		table.Index("period", "type", "aggregate", "bucket")              // For aggregate queries...
	})
}
