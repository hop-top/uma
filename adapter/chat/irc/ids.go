package irc

import "hop.top/uma/model"

// A message is named by its target and its server-issued msgid:
// "<target>:<msgid>", the target being the folded channel name or, for a
// private query, the folded nick of the other party. A msgid is unique per
// server, but every route that reads or changes a message names its target,
// so the target travels with it.
func messageID(target, msgid string) string { return target + ":" + msgid }

func (x *Instance) roomRef(target string) model.ExternalRef {
	return model.ExternalRef{Channel: x.channel.Ref, Namespace: Namespace, Kind: model.RefKindRoom, ID: target}
}

// accountRef names a services account: the verified identity.
func (x *Instance) accountRef(account string) model.ExternalRef {
	return model.ExternalRef{Channel: x.channel.Ref, Namespace: AccountNamespace, Kind: RefKindUser, ID: fold(account)}
}

// nickRef names a nick: the fallback identity of a sender without account.
func (x *Instance) nickRef(nick string) model.ExternalRef {
	return model.ExternalRef{Channel: x.channel.Ref, Namespace: NickNamespace, Kind: RefKindUser, ID: fold(nick)}
}
