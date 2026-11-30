package relay_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty/relay"
)

const sampleQuoteResponse = `{
	"requestId": "0x1796029653ec2cd558c3845e6310c51fb35d45490517b3d0d7cdf1b74c7ca828",
	"steps": [
		{
			"id": "approve",
			"action": "Confirm transaction in your wallet",
			"description": "Sign an approval for USDC",
			"kind": "transaction",
			"status": "incomplete",
			"data": {
				"from": "0x0000000000000000000000000000000000000003",
				"to": "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48",
				"data": "0x095ea7b3",
				"value": "0",
				"chainId": 1,
				"gas": "60563",
				"maxFeePerGas": "320309700",
				"maxPriorityFeePerGas": "102695154"
			}
		},
		{
			"id": "swap",
			"action": "Confirm transaction in your wallet",
			"description": "Swapping USDC for ETH",
			"kind": "transaction",
			"status": "incomplete",
			"data": {
				"from": "0x0000000000000000000000000000000000000003",
				"to": "0x5567954cd026cebfe486062cb75848e0f1c12e58",
				"data": "0xf9e4bab4",
				"value": "0",
				"chainId": 1,
				"gas": "393279",
				"maxFeePerGas": "320309700",
				"maxPriorityFeePerGas": "102695154"
			},
			"check": {
				"endpoint": "/intents/status/v3?requestId=0x1796029653ec2cd558c3845e6310c51fb35d45490517b3d0d7cdf1b74c7ca828",
				"method": "GET"
			}
		}
	],
	"fees": {
		"swap": {"usd": "0", "amount": "0", "amountFormatted": "0"},
		"execution": {"usd": "0", "amount": "0", "amountFormatted": "0"},
		"platform": {"usd": "0", "amount": "0", "amountFormatted": "0"},
		"app": {"usd": "-0.010725", "amount": "10725", "amountFormatted": "0.010725"},
		"sponsored": {"usd": "0", "amount": "0", "amountFormatted": "0"},
		"currency": {"chainId": 1, "address": "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48", "symbol": "USDC", "decimals": 6}
	},
	"details": {
		"operation": "swap",
		"sender": "0x0000000000000000000000000000000000000003",
		"recipient": "0x0000000000000000000000000000000000000003",
		"currencyIn": {"currency": {"chainId": 1, "address": "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48", "symbol": "USDC", "decimals": 6}, "amount": "1000000", "amountUsd": null, "minimumAmount": "1000000"},
		"currencyOut": {"currency": {"chainId": 1, "address": "0x0000000000000000000000000000000000000000", "symbol": "ETH", "decimals": 18}, "amount": "300000000000000", "amountUsd": null, "minimumAmount": "298500000000000"},
		"totalImpact": null,
		"swapImpact": null,
		"rate": "2e-9",
		"timeEstimate": 12,
		"userBalance": "0",
		"isFixedRate": false,
		"route": {
			"origin": {"inputCurrency": {"amount": "1000000", "amountUsd": null}, "outputCurrency": {"amount": "300000000000000", "amountUsd": null}, "router": "0x"},
			"destination": {"inputCurrency": {"amount": "300000000000000"}, "outputCurrency": {"amount": "300000000000000"}, "router": "kyberswap"}
		}
	},
	"originGas": {
		"currency": {"chainId": 1, "address": "0x0000000000000000000000000000000000000000", "symbol": "ETH", "decimals": 18},
		"amount": "125971078506300",
		"amountUsd": "0.208291",
		"minimumAmount": "125971078506300"
	}
}`

func TestDecodeQuote(t *testing.T) {
	var quote relay.Quote
	require.NoError(t, json.Unmarshal([]byte(sampleQuoteResponse), &quote))

	require.Equal(t, "0x1796029653ec2cd558c3845e6310c51fb35d45490517b3d0d7cdf1b74c7ca828", quote.RequestID)
	require.Len(t, quote.Steps, 2)

	approve := quote.Steps[0]
	require.Equal(t, relay.StepIDApprove, approve.ID)
	require.Equal(t, relay.StepKindTransaction, approve.Kind)
	require.Equal(t, "incomplete", approve.Status)
	require.Equal(t, "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48", approve.Data.To)
	require.Equal(t, "0", approve.Data.Value.String())
	require.Equal(t, "60563", approve.Data.Gas.String())
	require.Empty(t, approve.Check.Endpoint)

	swap := quote.Steps[1]
	require.Equal(t, "swap", swap.ID)
	require.Equal(t, "0x5567954cd026cebfe486062cb75848e0f1c12e58", swap.Data.To)
	require.Equal(t, "0xf9e4bab4", swap.Data.Data)
	require.Equal(t, "0", swap.Data.Value.String())
	require.Equal(t, "393279", swap.Data.Gas.String())
	require.Equal(t, "320309700", swap.Data.MaxFeePerGas.String())
	require.Equal(t, uint64(1), swap.Data.ChainID)
	require.Equal(t, "GET", swap.Check.Method)
	require.Contains(t, swap.Check.Endpoint, "/intents/status/v3?requestId=")

	require.Equal(t, "125971078506300", quote.OriginGas.Amount.String())
	require.Equal(t, "0x0000000000000000000000000000000000000000", quote.OriginGas.Currency.Address)

	require.Equal(t, "swap", quote.Details.Operation)
	require.EqualValues(t, 12, quote.Details.TimeEstimate)
	require.Equal(t, "2e-9", quote.Details.Rate)
	require.Equal(t, "1000000", quote.Details.CurrencyIn.Amount.String())
	require.Empty(t, quote.Details.CurrencyIn.AmountUsd) // null: unknown, not zero
	require.Equal(t, "300000000000000", quote.Details.CurrencyOut.Amount.String())
	require.Equal(t, "298500000000000", quote.Details.CurrencyOut.MinimumAmount.String())
	require.Equal(t, "0x", quote.Details.Route.Origin.Router)
	require.Equal(t, "kyberswap", quote.Details.Route.Destination.Router)
}

func TestDecodeBridgeQuoteWithoutOriginGas(t *testing.T) {
	const body = `{"requestId":"0x01","steps":[{"id":"deposit","kind":"transaction","status":"incomplete",
		"data":{"to":"0xaaaaaaae92cc1ceef79a038017889fdd26d23d4d","data":"0x00fad611","value":"1000","chainId":8453}}],"details":{}}`
	var quote relay.Quote
	require.NoError(t, json.Unmarshal([]byte(body), &quote))
	require.Len(t, quote.Steps, 1)
	require.Equal(t, "1000", quote.Steps[0].Data.Value.String())
	require.Nil(t, quote.Steps[0].Data.Gas)
	require.Nil(t, quote.OriginGas.Amount)
}

func TestDecodeQuoteTimeEstimateFormats(t *testing.T) {
	tests := []struct {
		name string
		json string
		want float64
	}{
		{name: "integer seconds as in swap quotes", json: `{"details":{"timeEstimate":15}}`, want: 15},
		{name: "fractional seconds as in bridge quotes", json: `{"details":{"timeEstimate":2.5}}`, want: 2.5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var quote relay.Quote
			require.NoError(t, json.Unmarshal([]byte(tt.json), &quote))
			require.Equal(t, tt.want, quote.Details.TimeEstimate)
		})
	}
}

func baseQuoteParams() relay.QuoteParams {
	return relay.QuoteParams{
		FromChainID:        walletCommon.BaseMainnet,
		ToChainID:          walletCommon.OptimismMainnet,
		FromToken:          common.HexToAddress("0x0000000000000000000000000000000000000001"),
		ToToken:            common.HexToAddress("0x0000000000000000000000000000000000000002"),
		FromAddress:        common.HexToAddress("0x0000000000000000000000000000000000000003"),
		ToAddress:          common.HexToAddress("0x0000000000000000000000000000000000000004"),
		AmountIn:           big.NewInt(1000),
		SlippagePercentage: 0.5,
	}
}

// quoteBodySeenBy fetches a quote against a stub server and returns the JSON body the client sent.
func quoteBodySeenBy(t *testing.T, client func(baseURL string) *relay.Client, p relay.QuoteParams) map[string]interface{} {
	t.Helper()
	var body map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/quote/v3", r.URL.Path)
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		_, err := w.Write([]byte("{}"))
		require.NoError(t, err)
	}))
	defer srv.Close()

	_, err := client(srv.URL).FetchQuote(context.Background(), p)
	require.NoError(t, err)
	return body
}

func unkeyedClient(baseURL string) *relay.Client {
	return relay.NewClientWithBaseURL(baseURL, walletCommon.BaseMainnet, relay.ReferrerDev, "")
}

func TestQuoteRequestBody(t *testing.T) {
	body := quoteBodySeenBy(t, unkeyedClient, baseQuoteParams())

	require.Equal(t, "0x0000000000000000000000000000000000000003", body["user"])
	require.EqualValues(t, walletCommon.BaseMainnet, body["originChainId"])
	require.EqualValues(t, walletCommon.OptimismMainnet, body["destinationChainId"])
	require.Equal(t, "0x0000000000000000000000000000000000000001", body["originCurrency"])
	require.Equal(t, "0x0000000000000000000000000000000000000002", body["destinationCurrency"])
	require.Equal(t, "1000", body["amount"])
	require.Equal(t, "EXACT_INPUT", body["tradeType"])
	require.Equal(t, "0x0000000000000000000000000000000000000004", body["recipient"])
	require.Equal(t, "50", body["slippageTolerance"])
	require.Equal(t, true, body["useRouteRacing"])

	// Relay rejects a referrer without a key, so it's only sent alongside one.
	require.NotContains(t, body, "referrer")
	keyed := quoteBodySeenBy(t, func(baseURL string) *relay.Client {
		return relay.NewClientWithBaseURL(baseURL, walletCommon.BaseMainnet, relay.ReferrerProd, "key")
	}, baseQuoteParams())
	require.Equal(t, relay.ReferrerProd, keyed["referrer"])

	// app fee: 65 bps to the Status fee address
	appFees, ok := body["appFees"].([]interface{})
	require.True(t, ok)
	require.Len(t, appFees, 1)
	fee := appFees[0].(map[string]interface{})
	require.Equal(t, relay.AppFeeRecipient.Hex(), fee["recipient"])
	require.Equal(t, "65", fee["fee"])
}

func TestQuoteRequestBodyDefaults(t *testing.T) {
	p := baseQuoteParams()
	p.ToChainID = 0
	p.SlippagePercentage = 0
	body := quoteBodySeenBy(t, unkeyedClient, p)
	require.EqualValues(t, walletCommon.BaseMainnet, body["destinationChainId"])
	require.NotContains(t, body, "slippageTolerance") // let Relay auto-calculate

	orig := relay.AppFeeRecipient
	relay.AppFeeRecipient = common.Address{}
	defer func() { relay.AppFeeRecipient = orig }()
	require.NotContains(t, quoteBodySeenBy(t, unkeyedClient, baseQuoteParams()), "appFees")
}

func TestFetchQuoteAPIError(t *testing.T) {
	for _, tc := range []struct {
		status  int
		code    string
		message string
	}{
		{http.StatusBadRequest, "NO_SWAP_ROUTES_FOUND", "No routes found"},
		{http.StatusUnauthorized, "UNAUTHORIZED_QUOTE", "Unauthorized: Check API Key or API session"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				require.NoError(t, json.NewEncoder(w).Encode(map[string]string{"message": tc.message, "errorCode": tc.code}))
			}))
			defer srv.Close()

			client := relay.NewClientWithBaseURL(srv.URL, walletCommon.BaseMainnet, relay.ReferrerDev, "")

			_, err := client.FetchQuote(context.Background(), baseQuoteParams())
			require.Error(t, err)
			var apiErr *relay.APIError
			require.True(t, errors.As(err, &apiErr))
			require.Equal(t, tc.code, apiErr.Code)
			require.Equal(t, tc.message, apiErr.Message)
			require.Contains(t, err.Error(), tc.code)
		})
	}
}

func TestFetchQuoteDecodesSteps(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/quote/v3", r.URL.Path)
		require.Equal(t, http.MethodPost, r.Method)
		_, err := w.Write([]byte(sampleQuoteResponse))
		require.NoError(t, err)
	}))
	defer srv.Close()

	client := relay.NewClientWithBaseURL(srv.URL, walletCommon.BaseMainnet, relay.ReferrerDev, "")

	quote, err := client.FetchQuote(context.Background(), baseQuoteParams())
	require.NoError(t, err)
	require.Len(t, quote.Steps, 2)
}
