// Package handlers holds the API's handlers.
package handlers

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// Unimplemented answers every operation with not_implemented (api-13). Each
// method's name is its operationId with the first letter in upper case.
type Unimplemented struct{}

var _ api.StrictServerInterface = Unimplemented{}

func notImplemented(operationID string) error {
	return problem.NotImplementedOperation(opmeta.SnakeName(operationID))
}

// GetAuthorizationServerMetadata answers not_implemented.
func (Unimplemented) GetAuthorizationServerMetadata(context.Context, api.GetAuthorizationServerMetadataRequestObject) (api.GetAuthorizationServerMetadataResponseObject, error) {
	return nil, notImplemented("getAuthorizationServerMetadata")
}

// GetLiveness answers not_implemented.
func (Unimplemented) GetLiveness(context.Context, api.GetLivenessRequestObject) (api.GetLivenessResponseObject, error) {
	return nil, notImplemented("getLiveness")
}

// RegisterClient answers not_implemented.
func (Unimplemented) RegisterClient(context.Context, api.RegisterClientRequestObject) (api.RegisterClientResponseObject, error) {
	return nil, notImplemented("registerClient")
}

// UpdateClient answers not_implemented.
func (Unimplemented) UpdateClient(context.Context, api.UpdateClientRequestObject) (api.UpdateClientResponseObject, error) {
	return nil, notImplemented("updateClient")
}

// RevokeToken answers not_implemented.
func (Unimplemented) RevokeToken(context.Context, api.RevokeTokenRequestObject) (api.RevokeTokenResponseObject, error) {
	return nil, notImplemented("revokeToken")
}

// IssueToken answers not_implemented.
func (Unimplemented) IssueToken(context.Context, api.IssueTokenRequestObject) (api.IssueTokenResponseObject, error) {
	return nil, notImplemented("issueToken")
}

// RemoveAdmin answers not_implemented.
func (Unimplemented) RemoveAdmin(context.Context, api.RemoveAdminRequestObject) (api.RemoveAdminResponseObject, error) {
	return nil, notImplemented("removeAdmin")
}

// ListAdmins answers not_implemented.
func (Unimplemented) ListAdmins(context.Context, api.ListAdminsRequestObject) (api.ListAdminsResponseObject, error) {
	return nil, notImplemented("listAdmins")
}

// AddAdmin answers not_implemented.
func (Unimplemented) AddAdmin(context.Context, api.AddAdminRequestObject) (api.AddAdminResponseObject, error) {
	return nil, notImplemented("addAdmin")
}

// ListChannels answers not_implemented.
func (Unimplemented) ListChannels(context.Context, api.ListChannelsRequestObject) (api.ListChannelsResponseObject, error) {
	return nil, notImplemented("listChannels")
}

// CreateChannel answers not_implemented.
func (Unimplemented) CreateChannel(context.Context, api.CreateChannelRequestObject) (api.CreateChannelResponseObject, error) {
	return nil, notImplemented("createChannel")
}

// DeleteChannel answers not_implemented.
func (Unimplemented) DeleteChannel(context.Context, api.DeleteChannelRequestObject) (api.DeleteChannelResponseObject, error) {
	return nil, notImplemented("deleteChannel")
}

// GetChannel answers not_implemented.
func (Unimplemented) GetChannel(context.Context, api.GetChannelRequestObject) (api.GetChannelResponseObject, error) {
	return nil, notImplemented("getChannel")
}

// RenameChannel answers not_implemented.
func (Unimplemented) RenameChannel(context.Context, api.RenameChannelRequestObject) (api.RenameChannelResponseObject, error) {
	return nil, notImplemented("renameChannel")
}

// GetAcl answers not_implemented.
func (Unimplemented) GetAcl(context.Context, api.GetAclRequestObject) (api.GetAclResponseObject, error) { //nolint:revive // the generated interface names it
	return nil, notImplemented("getAcl")
}

// ChangeAcl answers not_implemented.
func (Unimplemented) ChangeAcl(context.Context, api.ChangeAclRequestObject) (api.ChangeAclResponseObject, error) { //nolint:revive // the generated interface names it
	return nil, notImplemented("changeAcl")
}

// SetChannelCatchupBound answers not_implemented.
func (Unimplemented) SetChannelCatchupBound(context.Context, api.SetChannelCatchupBoundRequestObject) (api.SetChannelCatchupBoundResponseObject, error) {
	return nil, notImplemented("setChannelCatchupBound")
}

// CreateMemory answers not_implemented.
func (Unimplemented) CreateMemory(context.Context, api.CreateMemoryRequestObject) (api.CreateMemoryResponseObject, error) {
	return nil, notImplemented("createMemory")
}

// DeleteMemory answers not_implemented.
func (Unimplemented) DeleteMemory(context.Context, api.DeleteMemoryRequestObject) (api.DeleteMemoryResponseObject, error) {
	return nil, notImplemented("deleteMemory")
}

// GetMemory answers not_implemented.
func (Unimplemented) GetMemory(context.Context, api.GetMemoryRequestObject) (api.GetMemoryResponseObject, error) {
	return nil, notImplemented("getMemory")
}

// EditMemory answers not_implemented.
func (Unimplemented) EditMemory(context.Context, api.EditMemoryRequestObject) (api.EditMemoryResponseObject, error) {
	return nil, notImplemented("editMemory")
}

// ClearMemoryFlag answers not_implemented.
func (Unimplemented) ClearMemoryFlag(context.Context, api.ClearMemoryFlagRequestObject) (api.ClearMemoryFlagResponseObject, error) {
	return nil, notImplemented("clearMemoryFlag")
}

// GetMemoryHistory answers not_implemented.
func (Unimplemented) GetMemoryHistory(context.Context, api.GetMemoryHistoryRequestObject) (api.GetMemoryHistoryResponseObject, error) {
	return nil, notImplemented("getMemoryHistory")
}

// RestoreMemory answers not_implemented.
func (Unimplemented) RestoreMemory(context.Context, api.RestoreMemoryRequestObject) (api.RestoreMemoryResponseObject, error) {
	return nil, notImplemented("restoreMemory")
}

// GetHistory answers not_implemented.
func (Unimplemented) GetHistory(context.Context, api.GetHistoryRequestObject) (api.GetHistoryResponseObject, error) {
	return nil, notImplemented("getHistory")
}

// SendMessage answers not_implemented.
func (Unimplemented) SendMessage(context.Context, api.SendMessageRequestObject) (api.SendMessageResponseObject, error) {
	return nil, notImplemented("sendMessage")
}

// RedactMessage answers not_implemented.
func (Unimplemented) RedactMessage(context.Context, api.RedactMessageRequestObject) (api.RedactMessageResponseObject, error) {
	return nil, notImplemented("redactMessage")
}

// SetChannelRetention answers not_implemented.
func (Unimplemented) SetChannelRetention(context.Context, api.SetChannelRetentionRequestObject) (api.SetChannelRetentionResponseObject, error) {
	return nil, notImplemented("setChannelRetention")
}

// Unsubscribe answers not_implemented.
func (Unimplemented) Unsubscribe(context.Context, api.UnsubscribeRequestObject) (api.UnsubscribeResponseObject, error) {
	return nil, notImplemented("unsubscribe")
}

// Subscribe answers not_implemented.
func (Unimplemented) Subscribe(context.Context, api.SubscribeRequestObject) (api.SubscribeResponseObject, error) {
	return nil, notImplemented("subscribe")
}

// ListTasks answers not_implemented.
func (Unimplemented) ListTasks(context.Context, api.ListTasksRequestObject) (api.ListTasksResponseObject, error) {
	return nil, notImplemented("listTasks")
}

// CreateTask answers not_implemented.
func (Unimplemented) CreateTask(context.Context, api.CreateTaskRequestObject) (api.CreateTaskResponseObject, error) {
	return nil, notImplemented("createTask")
}

// DeleteTask answers not_implemented.
func (Unimplemented) DeleteTask(context.Context, api.DeleteTaskRequestObject) (api.DeleteTaskResponseObject, error) {
	return nil, notImplemented("deleteTask")
}

// GetTask answers not_implemented.
func (Unimplemented) GetTask(context.Context, api.GetTaskRequestObject) (api.GetTaskResponseObject, error) {
	return nil, notImplemented("getTask")
}

// UpdateTask answers not_implemented.
func (Unimplemented) UpdateTask(context.Context, api.UpdateTaskRequestObject) (api.UpdateTaskResponseObject, error) {
	return nil, notImplemented("updateTask")
}

// ClaimTask answers not_implemented.
func (Unimplemented) ClaimTask(context.Context, api.ClaimTaskRequestObject) (api.ClaimTaskResponseObject, error) {
	return nil, notImplemented("claimTask")
}

// ListTaskComments answers not_implemented.
func (Unimplemented) ListTaskComments(context.Context, api.ListTaskCommentsRequestObject) (api.ListTaskCommentsResponseObject, error) {
	return nil, notImplemented("listTaskComments")
}

// DeferTask answers not_implemented.
func (Unimplemented) DeferTask(context.Context, api.DeferTaskRequestObject) (api.DeferTaskResponseObject, error) {
	return nil, notImplemented("deferTask")
}

// GetTaskHistory answers not_implemented.
func (Unimplemented) GetTaskHistory(context.Context, api.GetTaskHistoryRequestObject) (api.GetTaskHistoryResponseObject, error) {
	return nil, notImplemented("getTaskHistory")
}

// ReleaseTask answers not_implemented.
func (Unimplemented) ReleaseTask(context.Context, api.ReleaseTaskRequestObject) (api.ReleaseTaskResponseObject, error) {
	return nil, notImplemented("releaseTask")
}

// UndeferTask answers not_implemented.
func (Unimplemented) UndeferTask(context.Context, api.UndeferTaskRequestObject) (api.UndeferTaskResponseObject, error) {
	return nil, notImplemented("undeferTask")
}

// ListEnrollmentTokens answers not_implemented.
func (Unimplemented) ListEnrollmentTokens(context.Context, api.ListEnrollmentTokensRequestObject) (api.ListEnrollmentTokensResponseObject, error) {
	return nil, notImplemented("listEnrollmentTokens")
}

// CreateEnrollmentToken answers not_implemented.
func (Unimplemented) CreateEnrollmentToken(context.Context, api.CreateEnrollmentTokenRequestObject) (api.CreateEnrollmentTokenResponseObject, error) {
	return nil, notImplemented("createEnrollmentToken")
}

// RevokeEnrollmentToken answers not_implemented.
func (Unimplemented) RevokeEnrollmentToken(context.Context, api.RevokeEnrollmentTokenRequestObject) (api.RevokeEnrollmentTokenResponseObject, error) {
	return nil, notImplemented("revokeEnrollmentToken")
}

// GetHealth answers not_implemented.
func (Unimplemented) GetHealth(context.Context, api.GetHealthRequestObject) (api.GetHealthResponseObject, error) {
	return nil, notImplemented("getHealth")
}

// ListIdentities answers not_implemented.
func (Unimplemented) ListIdentities(context.Context, api.ListIdentitiesRequestObject) (api.ListIdentitiesResponseObject, error) {
	return nil, notImplemented("listIdentities")
}

// CreateIdentity answers not_implemented.
func (Unimplemented) CreateIdentity(context.Context, api.CreateIdentityRequestObject) (api.CreateIdentityResponseObject, error) {
	return nil, notImplemented("createIdentity")
}

// ResetCredential answers not_implemented.
func (Unimplemented) ResetCredential(context.Context, api.ResetCredentialRequestObject) (api.ResetCredentialResponseObject, error) {
	return nil, notImplemented("resetCredential")
}

// RetireIdentity answers not_implemented.
func (Unimplemented) RetireIdentity(context.Context, api.RetireIdentityRequestObject) (api.RetireIdentityResponseObject, error) {
	return nil, notImplemented("retireIdentity")
}

// GetInfo answers not_implemented.
func (Unimplemented) GetInfo(context.Context, api.GetInfoRequestObject) (api.GetInfoResponseObject, error) {
	return nil, notImplemented("getInfo")
}

// MemoryFeedback answers not_implemented.
func (Unimplemented) MemoryFeedback(context.Context, api.MemoryFeedbackRequestObject) (api.MemoryFeedbackResponseObject, error) {
	return nil, notImplemented("memoryFeedback")
}

// ListScopes answers not_implemented.
func (Unimplemented) ListScopes(context.Context, api.ListScopesRequestObject) (api.ListScopesResponseObject, error) {
	return nil, notImplemented("listScopes")
}

// CreateScope answers not_implemented.
func (Unimplemented) CreateScope(context.Context, api.CreateScopeRequestObject) (api.CreateScopeResponseObject, error) {
	return nil, notImplemented("createScope")
}

// MarkScopeDone answers not_implemented.
func (Unimplemented) MarkScopeDone(context.Context, api.MarkScopeDoneRequestObject) (api.MarkScopeDoneResponseObject, error) {
	return nil, notImplemented("markScopeDone")
}

// RetireScope answers not_implemented.
func (Unimplemented) RetireScope(context.Context, api.RetireScopeRequestObject) (api.RetireScopeResponseObject, error) {
	return nil, notImplemented("retireScope")
}

// Search answers not_implemented.
func (Unimplemented) Search(context.Context, api.SearchRequestObject) (api.SearchResponseObject, error) {
	return nil, notImplemented("search")
}

// OpenSession answers not_implemented.
func (Unimplemented) OpenSession(context.Context, api.OpenSessionRequestObject) (api.OpenSessionResponseObject, error) {
	return nil, notImplemented("openSession")
}

// CloseSession answers not_implemented.
func (Unimplemented) CloseSession(context.Context, api.CloseSessionRequestObject) (api.CloseSessionResponseObject, error) {
	return nil, notImplemented("closeSession")
}

// Peek answers not_implemented.
func (Unimplemented) Peek(context.Context, api.PeekRequestObject) (api.PeekResponseObject, error) {
	return nil, notImplemented("peek")
}

// Receive answers not_implemented.
func (Unimplemented) Receive(context.Context, api.ReceiveRequestObject) (api.ReceiveResponseObject, error) {
	return nil, notImplemented("receive")
}

// TouchSession answers not_implemented.
func (Unimplemented) TouchSession(context.Context, api.TouchSessionRequestObject) (api.TouchSessionResponseObject, error) {
	return nil, notImplemented("touchSession")
}

// Watch answers not_implemented.
func (Unimplemented) Watch(context.Context, api.WatchRequestObject) (api.WatchResponseObject, error) {
	return nil, notImplemented("watch")
}

// SetStatus answers not_implemented.
func (Unimplemented) SetStatus(context.Context, api.SetStatusRequestObject) (api.SetStatusResponseObject, error) {
	return nil, notImplemented("setStatus")
}

// GetStatusHistory answers not_implemented.
func (Unimplemented) GetStatusHistory(context.Context, api.GetStatusHistoryRequestObject) (api.GetStatusHistoryResponseObject, error) {
	return nil, notImplemented("getStatusHistory")
}

// UnsubscribeTags answers not_implemented.
func (Unimplemented) UnsubscribeTags(context.Context, api.UnsubscribeTagsRequestObject) (api.UnsubscribeTagsResponseObject, error) {
	return nil, notImplemented("unsubscribeTags")
}

// ListTagSubscriptions answers not_implemented.
func (Unimplemented) ListTagSubscriptions(context.Context, api.ListTagSubscriptionsRequestObject) (api.ListTagSubscriptionsResponseObject, error) {
	return nil, notImplemented("listTagSubscriptions")
}

// SubscribeTags answers not_implemented.
func (Unimplemented) SubscribeTags(context.Context, api.SubscribeTagsRequestObject) (api.SubscribeTagsResponseObject, error) {
	return nil, notImplemented("subscribeTags")
}

// RemoveUser answers not_implemented.
func (Unimplemented) RemoveUser(context.Context, api.RemoveUserRequestObject) (api.RemoveUserResponseObject, error) {
	return nil, notImplemented("removeUser")
}

// ListUsers answers not_implemented.
func (Unimplemented) ListUsers(context.Context, api.ListUsersRequestObject) (api.ListUsersResponseObject, error) {
	return nil, notImplemented("listUsers")
}

// AddUser answers not_implemented.
func (Unimplemented) AddUser(context.Context, api.AddUserRequestObject) (api.AddUserResponseObject, error) {
	return nil, notImplemented("addUser")
}

// Whoami answers not_implemented.
func (Unimplemented) Whoami(context.Context, api.WhoamiRequestObject) (api.WhoamiResponseObject, error) {
	return nil, notImplemented("whoami")
}
