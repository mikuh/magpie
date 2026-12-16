package cli

import (
	"errors"
	"fmt"

	"github.com/yetone/magpie/internal/billing"
)

func billingCmd(args []string) error {
	if len(args) != 1 || args[0] != "migrate" {
		return errors.New(usageLines("billing"))
	}
	fmt.Println("Keep all billing writers stopped during migration and verification.")
	m, err := billing.Migrate()
	if err != nil {
		return err
	}
	fmt.Printf("Copied %d organizations, %d keys, %d organization administrators, %d prices and %d ledger entries (%d open holds) to PostgreSQL in %s.\n",
		m.Orgs, m.Keys, m.Admins, m.Prices, m.Entries, m.Holds, m.Currency)
	fmt.Println("The SQLite ledger is unchanged. Verify the balances and point every gateway and admin page at PostgreSQL before resuming traffic.")
	return nil
}
