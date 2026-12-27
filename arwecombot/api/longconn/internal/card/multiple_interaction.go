package card

import (
	"fmt"
)

type MultipleInteractionCard struct {
	Source       *CardSource         `json:"source,omitempty"`
	MainTitle    *CardTitle          `json:"main_title,omitempty"`
	TaskID       string              `json:"-"` // 仅兼容业务方输入，组装协议帧时忽略。
	SelectList   []CardSelectionItem `json:"select_list"`
	SubmitButton CardSubmitButton    `json:"submit_button"`
}

func (*MultipleInteractionCard) kind() Type          { return MultipleInteraction }
func (c *MultipleInteractionCard) interactive() bool { return true }
func (c *MultipleInteractionCard) validate() error {
	if err := common(c.Source, c.MainTitle, "", nil, nil); err != nil {
		return err
	}
	if err := c.SubmitButton.validate(); err != nil {
		return err
	}
	if len(c.SelectList) < 1 || len(c.SelectList) > 3 {
		return invalid("select_list")
	}
	keys := make(map[string]bool)
	for i, v := range c.SelectList {
		path := fmt.Sprintf("select_list[%d]", i)
		if keys[v.QuestionKey] {
			return invalid(path + ".question_key")
		}
		keys[v.QuestionKey] = true
		if err := v.validate(path); err != nil {
			return err
		}
	}
	return nil
}
