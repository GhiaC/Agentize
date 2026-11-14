package store

import "github.com/ghiac/agentize/mcpauth"

func (s *SQLiteStore) MCPStore() (*mcpauth.SQLStore, error) { return mcpauth.NewSQLiteStore(s.db) }
func (s *DBStore) MCPStore() (*mcpauth.SQLStore, error)     { return s.sqliteStore.MCPStore() }
