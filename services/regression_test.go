package services

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	apperrors "finance-dashboard/errors"
	"finance-dashboard/models"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
)

// Regression tests for concurrency and data-integrity bugs found by probing the API.

func TestRegression_ParallelRefreshOnlyOneWins(t *testing.T) {
	cleanupTables(testDB)
	service := &TokenService{DB: testDB, JWTSecret: "test-secret", AccessTokenExpiryMins: 15, RefreshTokenExpiryDays: 7}
	user := createTestUser(t, "Race", "race@example.com", "viewer")
	_, refresh, err := service.IssueTokenPair(user)
	assert.NoError(t, err)

	var wg sync.WaitGroup
	var mu sync.Mutex
	var winners []string
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, newRefresh, err := service.RefreshTokens(refresh); err == nil {
				mu.Lock()
				winners = append(winners, newRefresh)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	assert.Len(t, winners, 1, "exactly one parallel refresh may succeed")
	// The winner must still be usable: losers inside the grace window must not revoke the family.
	if len(winners) == 1 {
		_, _, err = service.RefreshTokens(winners[0])
		assert.NoError(t, err)
	}
}

func TestRegression_LedgerConcurrentPostsKeepBalances(t *testing.T) {
	cleanupTables(testDB)
	service := &LedgerService{DB: testDB}
	user := createTestUser(t, "Conc", "conc@example.com", "admin")
	cash := &models.Account{UserID: user.ID, Name: "Cash", Type: models.AccountAsset, Currency: "INR"}
	revenue := &models.Account{UserID: user.ID, Name: "Revenue", Type: models.AccountRevenue, Currency: "INR"}
	testDB.Create(cash)
	testDB.Create(revenue)

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := service.PostTransaction(PostTransactionRequest{Description: "sale", Entries: []LedgerEntryRequest{
				{AccountID: cash.ID, EntryType: models.Debit, Amount: decimal.NewFromInt(100), Currency: "INR"},
				{AccountID: revenue.ID, EntryType: models.Credit, Amount: decimal.NewFromInt(100), Currency: "INR"},
			}})
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	var got models.Account
	testDB.First(&got, "id = ?", cash.ID)
	assert.True(t, decimal.NewFromInt(1000).Equal(got.Balance), "balance was %s", got.Balance)
}

func TestRegression_LedgerRejectsBadAmountsAndCurrencies(t *testing.T) {
	cleanupTables(testDB)
	service := &LedgerService{DB: testDB}
	user := createTestUser(t, "Cur", "cur@example.com", "admin")
	inr := &models.Account{UserID: user.ID, Name: "Cash", Type: models.AccountAsset, Currency: "INR"}
	usd := &models.Account{UserID: user.ID, Name: "Revenue", Type: models.AccountRevenue, Currency: "USD"}
	inr2 := &models.Account{UserID: user.ID, Name: "Revenue INR", Type: models.AccountRevenue, Currency: "INR"}
	testDB.Create(inr)
	testDB.Create(usd)
	testDB.Create(inr2)

	// 5 decimal places used to be rounded differently on each side, unbalancing the ledger.
	_, err := service.PostTransaction(PostTransactionRequest{Description: "dust", Entries: []LedgerEntryRequest{
		{AccountID: inr.ID, EntryType: models.Debit, Amount: decimal.RequireFromString("0.00015"), Currency: "INR"},
		{AccountID: inr2.ID, EntryType: models.Credit, Amount: decimal.RequireFromString("0.00015"), Currency: "INR"},
	}})
	assert.ErrorContains(t, err, "at most 4 decimal places")

	_, err = service.PostTransaction(PostTransactionRequest{Description: "fx", Entries: []LedgerEntryRequest{
		{AccountID: inr.ID, EntryType: models.Debit, Amount: decimal.NewFromInt(100), Currency: "INR"},
		{AccountID: usd.ID, EntryType: models.Credit, Amount: decimal.NewFromInt(100), Currency: "USD"},
	}})
	assert.ErrorContains(t, err, "same currency")

	_, err = service.PostTransaction(PostTransactionRequest{Description: "lie", Entries: []LedgerEntryRequest{
		{AccountID: inr.ID, EntryType: models.Debit, Amount: decimal.NewFromInt(100), Currency: "USD"},
		{AccountID: inr2.ID, EntryType: models.Credit, Amount: decimal.NewFromInt(100), Currency: "USD"},
	}})
	assert.ErrorContains(t, err, "match its account")
}

func TestRegression_ConcurrentRegistrationSameEmail(t *testing.T) {
	cleanupTables(testDB)
	service := &AuthService{DB: testDB}

	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = service.Register("Dup", fmt.Sprintf("%sSame@Example.com", []string{"", " ", "", " ", ""}[i]), "password123", "")
		}(i)
	}
	wg.Wait()

	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
			continue
		}
		var appErr *apperrors.AppError
		if assert.ErrorAs(t, err, &appErr) {
			assert.Equal(t, http.StatusConflict, appErr.StatusCode, err.Error())
		}
	}
	assert.Equal(t, 1, ok)
}

func TestRegression_DeleteUserWithLedgerHistoryIsConflict(t *testing.T) {
	cleanupTables(testDB)
	user := createTestUser(t, "Hist", "hist@example.com", "viewer")
	cash := &models.Account{UserID: user.ID, Name: "Cash", Type: models.AccountAsset, Currency: "INR"}
	revenue := &models.Account{UserID: user.ID, Name: "Revenue", Type: models.AccountRevenue, Currency: "INR"}
	testDB.Create(cash)
	testDB.Create(revenue)
	_, err := (&LedgerService{DB: testDB}).PostTransaction(PostTransactionRequest{Description: "x", Entries: []LedgerEntryRequest{
		{AccountID: cash.ID, EntryType: models.Debit, Amount: decimal.NewFromInt(1)},
		{AccountID: revenue.ID, EntryType: models.Credit, Amount: decimal.NewFromInt(1)},
	}})
	assert.NoError(t, err)

	err = (&UserService{DB: testDB}).DeleteUser("", user.ID.String())
	var appErr *apperrors.AppError
	if assert.ErrorAs(t, err, &appErr) {
		assert.Equal(t, http.StatusConflict, appErr.StatusCode, err.Error())
	}
}

func TestRegression_UpdateWhitelists(t *testing.T) {
	cleanupTables(testDB)
	victim := createTestUser(t, "Victim", "victim@example.com", "viewer")
	attacker := createTestUser(t, "Attacker", "attacker@example.com", "analyst")

	_, err := (&UserService{DB: testDB}).UpdateUser("", victim.ID.String(), map[string]interface{}{"email": "x@evil.com"})
	assert.ErrorContains(t, err, "field cannot be updated")

	recSvc := &RecordService{DB: testDB}
	rec, err := recSvc.CreateRecord(&models.FinancialRecord{UserID: victim.ID, Amount: decimal.NewFromInt(5), Type: models.RecordIncome, Category: "salary", Date: time.Now()})
	assert.NoError(t, err)
	_, err = recSvc.UpdateRecord("", rec.ID.String(), map[string]interface{}{"user_id": attacker.ID.String()})
	assert.ErrorContains(t, err, "field cannot be updated")
}
