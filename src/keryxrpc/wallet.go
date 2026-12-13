package keryxrpc

import (
	"fmt"

	"github.com/keryx-labs/keryx-stratum-bridge/src/keryxrpc/keryxwire"
)

func (c *Client) GetInfo() (*keryxwire.GetInfoResponseMessage, error) {
	msg, err := c.roundTrip(&keryxwire.KaspadMessage{Payload: &keryxwire.KaspadMessage_GetInfoRequest{
		GetInfoRequest: &keryxwire.GetInfoRequestMessage{},
	}})
	if err != nil {
		return nil, err
	}
	response := msg.GetGetInfoResponse()
	if response == nil {
		return nil, fmt.Errorf("unexpected get-info response")
	}
	if response.Error != nil {
		return nil, fmt.Errorf("get-info RPC: %s", response.Error.Message)
	}
	return response, nil
}

func (c *Client) GetBlockDAGInfo() (*keryxwire.GetBlockDagInfoResponseMessage, error) {
	msg, err := c.roundTrip(&keryxwire.KaspadMessage{Payload: &keryxwire.KaspadMessage_GetBlockDagInfoRequest{
		GetBlockDagInfoRequest: &keryxwire.GetBlockDagInfoRequestMessage{},
	}})
	if err != nil {
		return nil, err
	}
	response := msg.GetGetBlockDagInfoResponse()
	if response == nil {
		return nil, fmt.Errorf("unexpected get-block-DAG-info response")
	}
	if response.Error != nil {
		return nil, fmt.Errorf("get-block-DAG-info RPC: %s", response.Error.Message)
	}
	return response, nil
}

func (c *Client) GetUTXOEntriesByOutpoints(outpoints []*keryxwire.RpcOutpoint) ([]*keryxwire.RpcUtxosByAddressesEntry, error) {
	msg, err := c.roundTrip(&keryxwire.KaspadMessage{Payload: &keryxwire.KaspadMessage_GetUtxoEntriesByOutpointsRequest{
		GetUtxoEntriesByOutpointsRequest: &keryxwire.GetUtxoEntriesByOutpointsRequestMessage{Outpoints: outpoints},
	}})
	if err != nil {
		return nil, err
	}
	response := msg.GetGetUtxoEntriesByOutpointsResponse()
	if response == nil {
		return nil, fmt.Errorf("unexpected get-UTXO-entries response")
	}
	if response.Error != nil {
		return nil, fmt.Errorf("get-UTXO-entries RPC: %s", response.Error.Message)
	}
	return response.Entries, nil
}
