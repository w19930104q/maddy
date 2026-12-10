/*
Maddy Mail Server - Composable all-in-one email server.
Copyright © 2026 Maddy Mail Server contributors

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/

package directory

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/foxcpp/maddy/framework/log"
	"github.com/foxcpp/maddy/internal/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestDirectory(t *testing.T) *Directory {
	t.Helper()
	path := filepath.Join(t.TempDir(), "directory.json")
	d, err := NewDirectory(path, testutils.Logger(t, "directory"))
	require.NoError(t, err)
	return d
}

func requireDirError(t *testing.T, err error, kind ErrorKind, messagePart string) {
	t.Helper()
	require.Error(t, err)
	var dirErr *Error
	require.ErrorAs(t, err, &dirErr)
	assert.Equal(t, kind, dirErr.Kind)
	assert.Contains(t, dirErr.Message, messagePart)
}

func TestDomainCRUDAndPersistence(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "directory.json")
	d, err := NewDirectory(path, testutils.Logger(t, "directory"))
	require.NoError(t, err)

	domain, err := d.CreateDomain("Example.COM")
	require.NoError(t, err)
	assert.Equal(t, "example.com", domain.Name)

	_, err = d.CreateDomain("example.com")
	requireDirError(t, err, KindConflict, "already exists")

	info, err := d.GetDomain("EXAMPLE.COM.")
	require.NoError(t, err)
	assert.Equal(t, "example.com", info.Name)

	renamed, err := d.RenameDomain("example.com", "example.org")
	require.NoError(t, err)
	assert.Equal(t, "example.org", renamed.Name)

	_, err = d.GetDomain("example.com")
	requireDirError(t, err, KindNotFound, "does not exist")

	_, err = d.DeleteDomain("example.org", false)
	require.NoError(t, err)

	// Reopen the same file to verify durable persistence.
	reopened, err := NewDirectory(path, testutils.Logger(t, "directory-reopen"))
	require.NoError(t, err)
	infos, err := reopened.ListDomainInfos()
	require.NoError(t, err)
	assert.Empty(t, infos)
}

func TestAliasExactWildcardAndResolution(t *testing.T) {
	t.Parallel()

	d := newTestDirectory(t)
	_, err := d.CreateDomain("example.com")
	require.NoError(t, err)

	alias, created, err := d.AddAlias(AddAliasInput{
		Alias:   "Sales@Example.COM",
		Account: "Alice@Example.COM",
	})
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, "sales@example.com", alias.Address)
	assert.Equal(t, "alice@example.com", alias.Target)
	assert.False(t, alias.Wildcard)

	// Canonicalization makes uppercase and Unicode-equivalent lookups match.
	target, ok, err := d.Lookup(context.Background(), "SALES@EXAMPLE.COM")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "alice@example.com", target)

	multi, err := d.LookupMulti(context.Background(), "sales@example.com")
	require.NoError(t, err)
	assert.Equal(t, []string{"alice@example.com"}, multi)

	// Before a catch-all exists, an ordinary managed address is a routing
	// domain member but has no alias rewrite.
	multi, err = d.LookupMulti(context.Background(), "alice@example.com")
	require.NoError(t, err)
	assert.Empty(t, multi)
	member, ok, err := d.Lookup(context.Background(), "alice@example.com")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "alice@example.com", member)

	// A concrete exact alias takes precedence over the catch-all.
	_, _, err = d.AddAlias(AddAliasInput{Alias: "*@example.com", Account: "postmaster@example.com"})
	require.NoError(t, err)
	_, _, err = d.AddAlias(AddAliasInput{Alias: "boss@example.com", Account: "ceo@example.com"})
	require.NoError(t, err)

	target, ok, err = d.Lookup(context.Background(), "anyone@example.com")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "postmaster@example.com", target)

	target, ok, err = d.Lookup(context.Background(), "boss@example.com")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "ceo@example.com", target)

	// The catch-all applies to a concrete address without an exact alias.
	target, ok, err = d.Lookup(context.Background(), "alice@example.com")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "postmaster@example.com", target)

	// The same alias cannot be assigned to another account.
	_, _, err = d.AddAlias(AddAliasInput{Alias: "sales@example.com", Account: "bob@example.com"})
	requireDirError(t, err, KindConflict, "already points to")

	// Re-adding the same mapping is idempotent.
	_, created, err = d.AddAlias(AddAliasInput{Alias: "sales@example.com", Account: "alice@example.com"})
	require.NoError(t, err)
	assert.False(t, created)

	removed, err := d.RemoveAlias("sales@example.com", "")
	require.NoError(t, err)
	assert.Equal(t, "sales@example.com", removed.Address)

	_, err = d.RemoveAlias("sales@example.com", "")
	requireDirError(t, err, KindNotFound, "does not exist")
}

func TestAliasValidationAndCycles(t *testing.T) {
	t.Parallel()

	t.Run("unknown domain", func(t *testing.T) {
		t.Parallel()
		d := newTestDirectory(t)
		_, _, err := d.AddAlias(AddAliasInput{Alias: "a@example.com", Account: "u@example.com"})
		requireDirError(t, err, KindNotFound, "not managed")
	})

	t.Run("unsupported wildcard pattern", func(t *testing.T) {
		t.Parallel()
		d := newTestDirectory(t)
		_, err := d.CreateDomain("example.com")
		require.NoError(t, err)
		_, _, err = d.AddAlias(AddAliasInput{Alias: "sales*@example.com", Account: "u@example.com"})
		requireDirError(t, err, KindInvalid, "catch-all form")
	})

	t.Run("direct cycle", func(t *testing.T) {
		t.Parallel()
		d := newTestDirectory(t)
		_, err := d.CreateDomain("example.com")
		require.NoError(t, err)

		_, _, err = d.AddAlias(AddAliasInput{Alias: "a@example.com", Account: "b@example.com"})
		require.NoError(t, err)
		_, _, err = d.AddAlias(AddAliasInput{Alias: "b@example.com", Account: "a@example.com"})
		requireDirError(t, err, KindConflict, "alias cycle")

		// The rejected transaction must not publish partial state.
		aliases, err := d.ListAliases(AliasFilter{})
		require.NoError(t, err)
		assert.Len(t, aliases, 1)
	})

	t.Run("cycle through catch-all", func(t *testing.T) {
		t.Parallel()
		d := newTestDirectory(t)
		_, err := d.CreateDomain("example.com")
		require.NoError(t, err)

		_, _, err = d.AddAlias(AddAliasInput{Alias: "*@example.com", Account: "loop@example.com"})
		require.NoError(t, err)
		_, _, err = d.AddAlias(AddAliasInput{Alias: "loop@example.com", Account: "other@example.com"})
		require.NoError(t, err)
		_, _, err = d.AddAlias(AddAliasInput{Alias: "other@example.com", Account: "someone@example.com"})
		require.NoError(t, err)
		_, _, err = d.AddAlias(AddAliasInput{Alias: "someone@example.com", Account: "loop@example.com"})
		requireDirError(t, err, KindConflict, "alias cycle")
	})

	t.Run("account scoped removal checks owner", func(t *testing.T) {
		t.Parallel()
		d := newTestDirectory(t)
		_, err := d.CreateDomain("example.com")
		require.NoError(t, err)
		_, _, err = d.AddAlias(AddAliasInput{Alias: "alias@example.com", Account: "alice@example.com"})
		require.NoError(t, err)

		_, err = d.RemoveAliasForAccount("alias@example.com", "bob@example.com", "", "")
		requireDirError(t, err, KindConflict, "points to")

		removed, err := d.RemoveAliasForAccount("alias", "alice@example.com", "example.com", "")
		require.NoError(t, err)
		assert.Equal(t, "alias@example.com", removed.Address)
	})
}

func TestDomainDeleteCascadesAliases(t *testing.T) {
	t.Parallel()

	d := newTestDirectory(t)
	_, err := d.CreateDomain("example.com")
	require.NoError(t, err)
	_, _, err = d.AddAlias(AddAliasInput{Alias: "a@example.com", Account: "u@example.com"})
	require.NoError(t, err)
	_, _, err = d.AddAlias(AddAliasInput{Alias: "*@example.com", Account: "postmaster@example.com"})
	require.NoError(t, err)

	_, err = d.DeleteDomain("example.com", false)
	requireDirError(t, err, KindConflict, "still has aliases")

	removed, err := d.DeleteDomain("example.com", true)
	require.NoError(t, err)
	assert.Equal(t, 2, removed)

	_, err = d.GetDomain("example.com")
	requireDirError(t, err, KindNotFound, "does not exist")
	aliases, err := d.ListAliases(AliasFilter{})
	require.NoError(t, err)
	assert.Empty(t, aliases)
}

func TestConcurrentAliasAddsAndDomainRenames(t *testing.T) {
	t.Parallel()

	t.Run("adds are not lost", func(t *testing.T) {
		t.Parallel()
		d := newTestDirectory(t)
		_, err := d.CreateDomain("example.com")
		require.NoError(t, err)

		const count = 64
		var wg sync.WaitGroup
		errs := make(chan error, count)
		for i := 0; i < count; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, _, err := d.AddAlias(AddAliasInput{
					Alias:   fmt.Sprintf("user%03d@example.com", i),
					Account: fmt.Sprintf("account%03d@example.com", i),
				})
				errs <- err
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}

		aliases, err := d.ListAliases(AliasFilter{Domain: "example.com"})
		require.NoError(t, err)
		assert.Len(t, aliases, count)
	})

	t.Run("concurrent renames have one serial winner", func(t *testing.T) {
		t.Parallel()
		d := newTestDirectory(t)
		_, err := d.CreateDomain("example.com")
		require.NoError(t, err)

		const count = 8
		var wg sync.WaitGroup
		var mu sync.Mutex
		winners := make([]string, 0, 1)
		errors := make([]error, 0, count)
		for i := 0; i < count; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				renamed, err := d.RenameDomain("example.com", fmt.Sprintf("domain%d.example", i))
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					winners = append(winners, renamed.Name)
				} else {
					errors = append(errors, err)
				}
			}(i)
		}
		wg.Wait()

		require.Len(t, winners, 1)
		assert.NotEqual(t, "example.com", winners[0])
		assert.Len(t, errors, count-1)

		infos, err := d.ListDomainInfos()
		require.NoError(t, err)
		require.Len(t, infos, 1)
		assert.Equal(t, winners[0], infos[0].Name)
	})
}

func TestLookupLatencyWithTenThousandAliases(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "directory.json")
	state := newState()
	now := time.Now().UTC()
	state.Domains["example.com"] = &Domain{Name: "example.com", CreatedAt: now, UpdatedAt: now}
	for i := 0; i < 10000; i++ {
		key := fmt.Sprintf("user%05d@example.com", i)
		state.Aliases[key] = &Alias{
			Address:   key,
			Domain:    "example.com",
			Target:    fmt.Sprintf("account%05d@example.com", i),
			CreatedAt: now,
			UpdatedAt: now,
		}
	}
	catchAll := "*@example.com"
	state.Aliases[catchAll] = &Alias{
		Address:   catchAll,
		Domain:    "example.com",
		Target:    "postmaster@example.com",
		Wildcard:  true,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, writeStateAtomic(path, state))

	d, err := NewDirectory(path, testutils.Logger(t, "directory-perf"))
	require.NoError(t, err)

	start := time.Now()
	target, ok, err := d.Lookup(context.Background(), "user09999@example.com")
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "account09999@example.com", target)
	assert.Less(t, elapsed, 100*time.Millisecond, "exact lookup took %v", elapsed)

	start = time.Now()
	target, ok, err = d.Lookup(context.Background(), "random-recipient@example.com")
	elapsed = time.Since(start)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "postmaster@example.com", target)
	assert.Less(t, elapsed, 100*time.Millisecond, "wildcard lookup took %v", elapsed)
}

func BenchmarkDirectoryLookupTenThousand(b *testing.B) {
	path := filepath.Join(b.TempDir(), "directory.json")
	state := newState()
	state.Domains["example.com"] = &Domain{Name: "example.com"}
	for i := 0; i < 10000; i++ {
		key := fmt.Sprintf("user%05d@example.com", i)
		state.Aliases[key] = &Alias{Address: key, Domain: "example.com", Target: fmt.Sprintf("account%05d@example.com", i)}
	}
	if err := writeStateAtomic(path, state); err != nil {
		b.Fatal(err)
	}
	d, err := NewDirectory(path, log.DefaultLogger.Sublogger("directory-bench"))
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := fmt.Sprintf("user%05d@example.com", i%10000)
		if _, ok, err := d.Lookup(ctx, key); err != nil || !ok {
			b.Fatalf("lookup %q failed: ok=%v err=%v", key, ok, err)
		}
	}
}
